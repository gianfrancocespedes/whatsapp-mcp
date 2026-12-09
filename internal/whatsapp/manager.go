// Package whatsapp gestiona la sesión de WhatsApp (whatsmeow): vinculación con código,
// reconexión, verificación de remitente y destinatario, envío y cierre de sesión.
package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// State es el estado de la vinculación.
type State string

const (
	StateWaitingLock State = "waiting_instance_lock" // otra instancia tiene la sesión o aún no arrancó
	StateUnpaired    State = "unpaired"
	StatePairing     State = "pairing"
	StatePaired      State = "paired"
)

// Errores de negocio. Sus mensajes llegan a Claude tal cual, por eso están en español
// y dicen qué hacer a continuación.
var (
	ErrNotReady          = errors.New("el servidor todavía no controla la sesión de WhatsApp (está arrancando u otra instancia la tiene); reintenta en unos segundos")
	ErrNotPaired         = errors.New("WhatsApp no está vinculado: usa la herramienta whatsapp_pair")
	ErrPairingInProgress = errors.New("hay una vinculación en curso: escribe el código en el teléfono del bot o consulta whatsapp_status")
	ErrAlreadyPaired     = errors.New("WhatsApp ya está vinculado; si quieres volver a vincularlo, usa primero whatsapp_logout")
	ErrDisconnected      = errors.New("WhatsApp está vinculado pero desconectado en este momento; la reconexión es automática, prueba de nuevo en un momento")
	ErrEmptyMessage      = errors.New("el mensaje está vacío")
)

// Options configura el Manager.
type Options struct {
	Sender           string // número del bot (solo dígitos)
	Recipient        string // número del usuario (solo dígitos)
	MaxMessageLength int
	// Vigencia que se informa para el código de emparejamiento. WhatsApp no la publica;
	// 160 s coincide con la duración total de los QR que rota whatsmeow.
	PairCodeTTL time.Duration
	// Tiempo máximo para que la conexión quede lista para emparejar y se obtenga el código.
	PairStartTimeout time.Duration
}

func (o *Options) setDefaults() {
	if o.PairCodeTTL == 0 {
		o.PairCodeTTL = 160 * time.Second
	}
	if o.PairStartTimeout == 0 {
		o.PairStartTimeout = 30 * time.Second
	}
}

// PairResult es el resultado de Pair.
type PairResult struct {
	Code      string
	ExpiresIn time.Duration
	Reused    bool // true si se devolvió el código de una vinculación ya en curso
}

// SendResult es el resultado de Send.
type SendResult struct {
	ID        string
	Timestamp time.Time
}

// Manager es el único punto de acceso a la sesión de WhatsApp.
//
// Concurrencia: opMu serializa las operaciones largas (Start, Pair, Logout y el
// reemplazo del cliente). mu protege el estado y solo se toma brevemente, nunca
// durante llamadas de red, para no bloquear el despacho de eventos de whatsmeow.
type Manager struct {
	opts      Options
	log       *slog.Logger
	newClient clientFactory
	purge     purgeFunc
	now       func() time.Time

	opMu sync.Mutex

	mu               sync.Mutex
	ctx              context.Context // contexto de vida de la aplicación (fijado en Start)
	started          bool
	client           waClient
	state            State
	connected        bool
	code             string
	codeExpires      time.Time
	cancelPair       context.CancelFunc
	pairGen          uint64
	sessionUser      string
	senderMismatch   bool
	recipientJID     types.JID
	recipientChecked bool
	recipientInvalid bool
}

// New crea un Manager sobre el sqlstore de whatsmeow. db es la misma base del
// sqlstore y se usa para vaciar los datos de WhatsApp al cerrar la sesión. Hay que
// llamar a Start después de obtener el advisory lock de instancia.
func New(container *sqlstore.Container, db *sql.DB, opts Options, log *slog.Logger) *Manager {
	purge := func(ctx context.Context) (int, error) { return PurgeStore(ctx, db) }
	return newManager(realFactory(container, log), purge, opts, log)
}

func newManager(factory clientFactory, purge purgeFunc, opts Options, log *slog.Logger) *Manager {
	opts.setDefaults()
	return &Manager{
		opts:      opts,
		log:       log.With("component", "whatsapp"),
		newClient: factory,
		purge:     purge,
		now:       time.Now,
		ctx:       context.Background(),
		state:     StateWaitingLock,
	}
}

// Start carga la sesión guardada y, si existe, conecta. Si no hay sesión, queda
// sin vincular a la espera de whatsapp_pair. ctx debe durar lo que la aplicación.
func (m *Manager) Start(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	cli, err := m.newClient(ctx)
	if err != nil {
		return err
	}
	m.attach(cli)

	m.mu.Lock()
	m.ctx = ctx
	m.client = cli
	m.started = true
	paired := false
	if id := cli.StoredID(); id != nil {
		m.state = StatePaired
		m.setSessionLocked(id.User)
		paired = true
	} else {
		m.state = StateUnpaired
	}
	m.mu.Unlock()

	if paired {
		m.log.Info("sesión de WhatsApp encontrada; conectando")
		go m.connectWithRetry(ctx, cli)
	} else {
		// Sin sesión no debe quedar ningún dato de WhatsApp (p. ej. restos de una
		// desvinculación ocurrida con el servidor apagado).
		_ = m.purgeData(ctx, "arranque sin sesión")
		m.log.Warn("WhatsApp sin vincular; usa la herramienta whatsapp_pair")
	}
	return nil
}

// purgeData vacía todos los datos de WhatsApp guardados. Solo con la sesión cerrada.
func (m *Manager) purgeData(ctx context.Context, reason string) error {
	n, err := m.purge(ctx)
	if err != nil {
		m.log.Error("no se pudieron borrar los datos de WhatsApp", "motivo", reason, "error", err)
		return err
	}
	m.log.Info("datos de WhatsApp borrados", "motivo", reason, "tablas", n)
	return nil
}

// connectWithRetry conecta el cliente reintentando con espera creciente. Tras la
// primera conexión, whatsmeow se encarga de reconectar por su cuenta.
func (m *Manager) connectWithRetry(ctx context.Context, cli waClient) {
	wait := 5 * time.Second
	for {
		if m.currentClient() != cli {
			return
		}
		err := cli.Connect()
		if err == nil || errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			return
		}
		m.log.Warn("no se pudo conectar con WhatsApp; se reintentará", "error", err, "en", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}

// attach registra el manejador de eventos. Los eventos de un cliente que ya no es
// el actual se ignoran.
func (m *Manager) attach(cli waClient) {
	cli.AddEventHandler(func(evt any) { m.handleEvent(cli, evt) })
}

func (m *Manager) handleEvent(cli waClient, evt any) {
	m.mu.Lock()
	if m.client != cli {
		m.mu.Unlock()
		return
	}
	switch e := evt.(type) {
	case *events.PairSuccess:
		m.state = StatePaired
		m.clearPairLocked(false) // el canal de QR termina solo con "success"
		m.setSessionLocked(e.ID.User)
		m.mu.Unlock()
		m.log.Info("WhatsApp vinculado correctamente", "platform", e.Platform)

	case *events.Connected:
		m.connected = true
		ctx := m.ctx
		m.mu.Unlock()
		m.log.Info("conectado a WhatsApp")
		go func() { _ = m.checkRecipient(ctx, cli) }()

	case *events.Disconnected:
		m.connected = false
		m.mu.Unlock()
		m.log.Warn("desconectado de WhatsApp")

	case *events.LoggedOut:
		m.connected = false
		m.mu.Unlock()
		m.log.Warn("la sesión de WhatsApp se cerró desde el teléfono o por WhatsApp; hay que volver a vincular con whatsapp_pair",
			"on_connect", e.OnConnect, "reason", e.Reason.String())
		go m.handleRemoteLogout(cli)

	case *events.StreamReplaced:
		m.connected = false
		m.mu.Unlock()
		m.log.Error("otra conexión reemplazó esta sesión de WhatsApp (¿hay otra instancia corriendo?)")

	case *events.TemporaryBan:
		m.mu.Unlock()
		m.log.Error("WhatsApp aplicó un bloqueo temporal al número del bot", "detalle", e.String())

	case *events.ClientOutdated:
		m.mu.Unlock()
		m.log.Error("WhatsApp rechazó la conexión por versión desactualizada; actualiza whatsmeow")

	case *events.ConnectFailure:
		m.mu.Unlock()
		m.log.Error("WhatsApp rechazó la conexión", "reason", e.Reason.String(), "message", e.Message)

	default:
		m.mu.Unlock()
	}
}

// handleRemoteLogout reemplaza el cliente tras un logout iniciado fuera del servidor.
func (m *Manager) handleRemoteLogout(cli waClient) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.currentClient() != cli {
		return
	}
	_ = m.purgeData(m.appCtx(), "sesión cerrada desde el teléfono o por WhatsApp")
	if err := m.replaceClient(m.appCtx()); err != nil {
		m.log.Error("no se pudo preparar un cliente nuevo tras el logout", "error", err)
	}
}

// replaceClient crea un cliente nuevo (dispositivo sin sesión) y deja el estado en
// "sin vincular". Requiere opMu.
func (m *Manager) replaceClient(ctx context.Context) error {
	cli, err := m.newClient(ctx)
	if err != nil {
		m.mu.Lock()
		m.client = nil
		m.resetSessionLocked()
		m.mu.Unlock()
		return err
	}
	m.attach(cli)
	m.mu.Lock()
	m.client = cli
	m.resetSessionLocked()
	m.mu.Unlock()
	return nil
}

// Pair inicia la vinculación y devuelve el código de emparejamiento. Si ya hay una
// vinculación con el código vigente, devuelve el mismo código.
func (m *Manager) Pair(ctx context.Context) (PairResult, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return PairResult{}, ErrNotReady
	}
	switch m.state {
	case StatePaired:
		m.mu.Unlock()
		return PairResult{}, ErrAlreadyPaired
	case StatePairing:
		if now := m.now(); now.Before(m.codeExpires) {
			r := PairResult{Code: m.code, ExpiresIn: m.codeExpires.Sub(now), Reused: true}
			m.mu.Unlock()
			return r, nil
		}
		// El código venció: se cancela la vinculación anterior y se empieza otra.
		m.clearPairLocked(true)
		m.state = StateUnpaired
		m.pairGen++
	}
	cli := m.client
	m.mu.Unlock()

	if cli == nil {
		if err := m.replaceClient(ctx); err != nil {
			return PairResult{}, err
		}
		cli = m.currentClient()
	}
	if cli.IsConnected() {
		cli.Disconnect()
	}

	// pairCtx vive más que la petición: la espera de confirmación sigue en segundo plano.
	pairCtx, cancel := context.WithTimeout(m.appCtx(), m.opts.PairCodeTTL+30*time.Second)
	ch, err := cli.GetQRChannel(pairCtx)
	if err != nil {
		cancel()
		return PairResult{}, fmt.Errorf("preparando la vinculación: %w", err)
	}
	if err := cli.Connect(); err != nil {
		cancel()
		return PairResult{}, fmt.Errorf("conectando con WhatsApp para vincular: %w", err)
	}

	startCtx, startCancel := context.WithTimeout(ctx, m.opts.PairStartTimeout)
	defer startCancel()
	select {
	case item, ok := <-ch:
		if !ok || item.Event != whatsmeow.QRChannelEventCode {
			cancel()
			return PairResult{}, fmt.Errorf("WhatsApp no quedó listo para vincular (%s)", describeQRItem(item, ok))
		}
	case <-startCtx.Done():
		cancel()
		return PairResult{}, errors.New("se agotó el tiempo esperando a WhatsApp para vincular; vuelve a intentarlo")
	}

	code, err := cli.PairPhone(startCtx, m.opts.Sender, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		cancel()
		return PairResult{}, fmt.Errorf("pidiendo el código de emparejamiento: %w", err)
	}

	m.mu.Lock()
	m.pairGen++
	gen := m.pairGen
	m.state = StatePairing
	m.code = code
	m.codeExpires = m.now().Add(m.opts.PairCodeTTL)
	m.cancelPair = cancel
	m.mu.Unlock()

	// Respaldo: el código también queda en los logs.
	m.log.Info("código de emparejamiento generado", "code", code, "vigencia", m.opts.PairCodeTTL)
	go m.watchPairing(pairCtx, cancel, ch, gen)
	return PairResult{Code: code, ExpiresIn: m.opts.PairCodeTTL}, nil
}

// watchPairing consume el canal de QR hasta que la vinculación termina.
func (m *Manager) watchPairing(ctx context.Context, cancel context.CancelFunc, ch <-chan whatsmeow.QRChannelItem, gen uint64) {
	defer cancel()
	for {
		select {
		case item, ok := <-ch:
			if !ok {
				m.endPairing(gen)
				return
			}
			switch {
			case item.Event == whatsmeow.QRChannelEventCode:
				continue // rotación de QR: el código de emparejamiento sigue en uso
			case item == whatsmeow.QRChannelSuccess:
				return // el evento PairSuccess ya actualizó el estado
			default:
				m.log.Warn("la vinculación terminó sin éxito", "motivo", describeQRItem(item, true))
				m.endPairing(gen)
				return
			}
		case <-ctx.Done():
			m.endPairing(gen)
			return
		}
	}
}

// endPairing vuelve a "sin vincular" si la vinculación gen sigue siendo la actual.
func (m *Manager) endPairing(gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pairGen == gen && m.state == StatePairing {
		m.state = StateUnpaired
		m.clearPairLocked(false)
	}
}

// Logout cierra la sesión de WhatsApp o cancela la vinculación en curso.
// Devuelve un mensaje para el usuario.
func (m *Manager) Logout(ctx context.Context) (string, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return "", ErrNotReady
	}
	switch m.state {
	case StatePairing:
		m.clearPairLocked(true)
		m.state = StateUnpaired
		m.pairGen++
		m.mu.Unlock()
		m.log.Info("vinculación en curso cancelada por whatsapp_logout")
		return withPurgeNote(ctx, m, "Se canceló la vinculación en curso. No había ninguna sesión activa."), nil
	case StateUnpaired:
		m.mu.Unlock()
		return withPurgeNote(ctx, m, "No hay ninguna sesión de WhatsApp vinculada."), nil
	}
	cli := m.client
	m.mu.Unlock()

	msg := "Sesión de WhatsApp cerrada. Para volver a vincular, usa whatsapp_pair."
	if err := cli.Logout(ctx); err != nil {
		// No se pudo avisar a WhatsApp (p. ej. sin conexión): se fuerza el cierre local.
		m.log.Warn("logout remoto fallido; se borra la sesión local", "error", err)
		cli.Disconnect()
		if derr := cli.DeleteSession(ctx); derr != nil {
			return "", fmt.Errorf("no se pudo cerrar la sesión: %v; tampoco se pudo borrar la sesión local: %w", err, derr)
		}
		msg = "No se pudo avisar a WhatsApp, pero se borró la sesión local. Revisa «Dispositivos vinculados» en el teléfono del bot y elimina este dispositivo si sigue apareciendo. Para volver a vincular, usa whatsapp_pair."
	}
	m.log.Info("sesión de WhatsApp cerrada por whatsapp_logout")
	msg = withPurgeNote(ctx, m, msg)
	if err := m.replaceClient(ctx); err != nil {
		return "", fmt.Errorf("sesión cerrada, pero no se pudo preparar un cliente nuevo: %w", err)
	}
	return msg, nil
}

// withPurgeNote vacía los datos de WhatsApp y añade el resultado al mensaje.
func withPurgeNote(ctx context.Context, m *Manager, msg string) string {
	if err := m.purgeData(ctx, "whatsapp_logout"); err != nil {
		return msg + " Aviso: no se pudieron borrar todos los datos de WhatsApp guardados en el servidor; revisa los logs."
	}
	return msg + " Se borraron todos los datos de WhatsApp guardados en el servidor."
}

// Send envía un mensaje de texto al destinatario configurado.
func (m *Manager) Send(ctx context.Context, text string) (SendResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return SendResult{}, ErrEmptyMessage
	}
	if n := utf8.RuneCountInString(text); n > m.opts.MaxMessageLength {
		return SendResult{}, fmt.Errorf("el mensaje tiene %d caracteres y el máximo es %d; acórtalo o divídelo en varios mensajes", n, m.opts.MaxMessageLength)
	}

	m.mu.Lock()
	if err := m.sendableLocked(); err != nil {
		m.mu.Unlock()
		return SendResult{}, err
	}
	cli := m.client
	checked := m.recipientChecked
	m.mu.Unlock()

	if !checked {
		if err := m.checkRecipient(ctx, cli); err != nil {
			return SendResult{}, err
		}
	}
	m.mu.Lock()
	if err := m.sendableLocked(); err != nil {
		m.mu.Unlock()
		return SendResult{}, err
	}
	jid := m.recipientJID
	m.mu.Unlock()

	resp, err := cli.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		return SendResult{}, fmt.Errorf("WhatsApp no aceptó el mensaje: %w", err)
	}
	m.log.Info("mensaje enviado", "id", resp.ID, "caracteres", utf8.RuneCountInString(text))
	return SendResult{ID: resp.ID, Timestamp: resp.Timestamp}, nil
}

// sendableLocked devuelve por qué no se puede enviar ahora, o nil. Requiere mu.
func (m *Manager) sendableLocked() error {
	switch {
	case !m.started:
		return ErrNotReady
	case m.state == StateUnpaired:
		return ErrNotPaired
	case m.state == StatePairing:
		return ErrPairingInProgress
	case m.senderMismatch:
		return m.senderMismatchErrLocked()
	case !m.connected:
		return ErrDisconnected
	case m.recipientChecked && m.recipientInvalid:
		return fmt.Errorf("el número destinatario %s no tiene WhatsApp; revisa WA_RECIPIENT", m.opts.Recipient)
	}
	return nil
}

func (m *Manager) senderMismatchErrLocked() error {
	return fmt.Errorf("la sesión vinculada es del número %s, pero WA_SENDER es %s; envíos bloqueados. Usa whatsapp_logout y luego whatsapp_pair", m.sessionUser, m.opts.Sender)
}

// checkRecipient verifica con WhatsApp que el destinatario tenga cuenta y guarda su JID.
func (m *Manager) checkRecipient(ctx context.Context, cli waClient) error {
	resp, err := cli.IsOnWhatsApp(ctx, []string{"+" + m.opts.Recipient})
	if err != nil {
		m.log.Warn("no se pudo verificar el destinatario", "error", err)
		return fmt.Errorf("no se pudo verificar el número destinatario con WhatsApp: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client != cli {
		return nil
	}
	m.recipientChecked = true
	if len(resp) == 0 || !resp[0].IsIn {
		m.recipientInvalid = true
		m.log.Error("el número destinatario no tiene WhatsApp; envíos bloqueados", "recipient", m.opts.Recipient)
		return nil
	}
	m.recipientInvalid = false
	m.recipientJID = resp[0].JID
	if m.recipientJID.IsEmpty() {
		m.recipientJID = types.NewJID(m.opts.Recipient, types.DefaultUserServer)
	}
	return nil
}

// Shutdown cancela la vinculación en curso y desconecta. No toma opMu para no
// esperar a una vinculación que está arrancando.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.clearPairLocked(true)
	cli := m.client
	m.started = false
	m.mu.Unlock()
	if cli != nil {
		cli.Disconnect()
	}
}

// --- ayudas internas (las que terminan en Locked requieren mu) ---

func (m *Manager) currentClient() waClient {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.client
}

func (m *Manager) appCtx() context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ctx
}

func (m *Manager) setSessionLocked(user string) {
	m.sessionUser = user
	m.senderMismatch = user != m.opts.Sender
	if m.senderMismatch {
		m.log.Error("la sesión vinculada no corresponde a WA_SENDER; envíos bloqueados",
			"session", user, "expected", m.opts.Sender)
	}
}

func (m *Manager) resetSessionLocked() {
	m.clearPairLocked(true)
	m.pairGen++
	m.state = StateUnpaired
	m.connected = false
	m.sessionUser = ""
	m.senderMismatch = false
	m.recipientJID = types.JID{}
	m.recipientChecked = false
	m.recipientInvalid = false
}

func (m *Manager) clearPairLocked(cancel bool) {
	if cancel && m.cancelPair != nil {
		m.cancelPair()
	}
	m.cancelPair = nil
	m.code = ""
	m.codeExpires = time.Time{}
}

func describeQRItem(item whatsmeow.QRChannelItem, ok bool) string {
	switch {
	case !ok:
		return "canal cerrado"
	case item.Error != nil:
		return fmt.Sprintf("%s: %v", item.Event, item.Error)
	default:
		return item.Event
	}
}
