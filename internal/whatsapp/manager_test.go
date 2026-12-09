package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	sender    = "51900000001"
	recipient = "51900000002"
)

// fakeClient simula *whatsmeow.Client.
type fakeClient struct {
	mu         sync.Mutex
	storedID   *types.JID
	connected  bool
	handlers   []whatsmeow.EventHandler
	qrCh       chan whatsmeow.QRChannelItem
	qrCtx      context.Context
	pairCalls  int
	onWhatsApp bool
	sent       []string
	logoutErr  error
	logouts    int
	deletes    int
}

func (f *fakeClient) Connect() error {
	f.mu.Lock()
	f.connected = true
	ch := f.qrCh
	f.mu.Unlock()
	if ch != nil {
		ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "qr-data"}
	}
	return nil
}
func (f *fakeClient) Disconnect() { f.mu.Lock(); f.connected = false; f.mu.Unlock() }
func (f *fakeClient) IsConnected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}
func (f *fakeClient) AddEventHandler(h whatsmeow.EventHandler) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers = append(f.handlers, h)
	return uint32(len(f.handlers))
}
func (f *fakeClient) GetQRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.qrCh = make(chan whatsmeow.QRChannelItem, 8)
	f.qrCtx = ctx
	return f.qrCh, nil
}
func (f *fakeClient) PairPhone(_ context.Context, phone string, _ bool, _ whatsmeow.PairClientType, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if phone != sender {
		return "", fmt.Errorf("teléfono inesperado %s", phone)
	}
	f.pairCalls++
	return fmt.Sprintf("CODE-%04d", f.pairCalls), nil
}
func (f *fakeClient) IsOnWhatsApp(_ context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []types.IsOnWhatsAppResponse{{
		Query: phones[0],
		IsIn:  f.onWhatsApp,
		JID:   types.NewJID(strings.TrimPrefix(phones[0], "+"), types.DefaultUserServer),
	}}, nil
}
func (f *fakeClient) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if to.User != recipient {
		return whatsmeow.SendResponse{}, fmt.Errorf("destinatario inesperado %s", to)
	}
	f.sent = append(f.sent, msg.GetConversation())
	return whatsmeow.SendResponse{ID: "MSG1", Timestamp: time.Unix(1700000000, 0)}, nil
}
func (f *fakeClient) Logout(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logouts++
	if f.logoutErr != nil {
		return f.logoutErr
	}
	f.connected = false
	f.storedID = nil
	return nil
}
func (f *fakeClient) StoredID() *types.JID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.storedID
}
func (f *fakeClient) DeleteSession(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	f.storedID = nil
	return nil
}

// dispatch entrega un evento a los manejadores registrados, como haría whatsmeow.
func (f *fakeClient) dispatch(evt any) {
	f.mu.Lock()
	hs := append([]whatsmeow.EventHandler{}, f.handlers...)
	f.mu.Unlock()
	for _, h := range hs {
		h(evt)
	}
}

type harness struct {
	m       *Manager
	cmu     sync.Mutex
	clients []*fakeClient
	now     time.Time
	// configuración del próximo cliente creado
	nextStoredID *types.JID
	onWhatsApp   bool
	purges       int
	purgeErr     error
}

func (h *harness) purgeCount() int {
	h.cmu.Lock()
	defer h.cmu.Unlock()
	return h.purges
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{now: time.Unix(1700000000, 0), onWhatsApp: true}
	factory := func(context.Context) (waClient, error) {
		h.cmu.Lock()
		defer h.cmu.Unlock()
		c := &fakeClient{storedID: h.nextStoredID, onWhatsApp: h.onWhatsApp}
		h.nextStoredID = nil
		h.clients = append(h.clients, c)
		return c, nil
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	purge := func(context.Context) (int, error) {
		h.cmu.Lock()
		defer h.cmu.Unlock()
		h.purges++
		return 17, h.purgeErr
	}
	h.m = newManager(factory, purge, Options{Sender: sender, Recipient: recipient, MaxMessageLength: 20}, log)
	h.m.now = func() time.Time { return h.now }
	t.Cleanup(h.m.Shutdown)
	return h
}

func (h *harness) client() *fakeClient {
	h.cmu.Lock()
	defer h.cmu.Unlock()
	return h.clients[len(h.clients)-1]
}

func (h *harness) numClients() int {
	h.cmu.Lock()
	defer h.cmu.Unlock()
	return len(h.clients)
}

func (h *harness) start(t *testing.T) {
	t.Helper()
	if err := h.m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

// pairAndConnect simula una vinculación completa y la conexión posterior.
func (h *harness) pairAndConnect(t *testing.T) {
	t.Helper()
	if _, err := h.m.Pair(context.Background()); err != nil {
		t.Fatalf("Pair: %v", err)
	}
	c := h.client()
	c.dispatch(&events.PairSuccess{ID: types.NewJID(sender, types.DefaultUserServer)})
	c.dispatch(&events.Connected{})
	waitFor(t, func() bool { return h.m.Status().RecipientChecked })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("la condición no se cumplió a tiempo")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNotReadyBeforeStart(t *testing.T) {
	h := newHarness(t)
	if _, err := h.m.Pair(context.Background()); !errors.Is(err, ErrNotReady) {
		t.Errorf("Pair antes de Start: %v", err)
	}
	if _, err := h.m.Send(context.Background(), "hola"); !errors.Is(err, ErrNotReady) {
		t.Errorf("Send antes de Start: %v", err)
	}
	if s := h.m.Status(); s.State != StateWaitingLock {
		t.Errorf("estado = %s", s.State)
	}
}

func TestRepeatedPairReturnsSameCode(t *testing.T) {
	h := newHarness(t)
	h.start(t)

	r1, err := h.m.Pair(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(30 * time.Second)
	r2, err := h.m.Pair(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r1.Code != r2.Code || !r2.Reused {
		t.Errorf("códigos distintos: %q y %q (reused=%v)", r1.Code, r2.Code, r2.Reused)
	}
	if r2.ExpiresIn != 130*time.Second {
		t.Errorf("tiempo restante = %v, se esperaba 130s", r2.ExpiresIn)
	}
	if n := h.client().pairCalls; n != 1 {
		t.Errorf("PairPhone se llamó %d veces, se esperaba 1", n)
	}
	if s := h.m.Status(); s.State != StatePairing || s.PairingCode != r1.Code {
		t.Errorf("estado inesperado: %+v", s)
	}
}

func TestPairAfterExpiryGeneratesNewCode(t *testing.T) {
	h := newHarness(t)
	h.start(t)

	r1, _ := h.m.Pair(context.Background())
	firstCtx := h.client().qrCtx
	h.now = h.now.Add(161 * time.Second)
	r2, err := h.m.Pair(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r1.Code == r2.Code || r2.Reused {
		t.Errorf("se esperaba un código nuevo: %q y %q", r1.Code, r2.Code)
	}
	if firstCtx.Err() == nil {
		t.Error("la vinculación anterior no se canceló")
	}
}

func TestLogoutCancelsPairing(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	if _, err := h.m.Pair(context.Background()); err != nil {
		t.Fatal(err)
	}
	pairCtx := h.client().qrCtx

	msg, err := h.m.Logout(context.Background())
	if err != nil || !strings.Contains(msg, "canceló") {
		t.Fatalf("Logout: %q, %v", msg, err)
	}
	if pairCtx.Err() == nil {
		t.Error("el contexto de la vinculación no se canceló")
	}
	if s := h.m.Status(); s.State != StateUnpaired || s.PairingCode != "" {
		t.Errorf("estado inesperado: %+v", s)
	}
}

func TestPairWhenPaired(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)
	if _, err := h.m.Pair(context.Background()); !errors.Is(err, ErrAlreadyPaired) {
		t.Errorf("error = %v, se esperaba ErrAlreadyPaired", err)
	}
}

func TestSendSuccess(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)

	if !h.m.Status().Ready() {
		t.Fatalf("no está listo: %+v", h.m.Status())
	}
	res, err := h.m.Send(context.Background(), "  hola mundo  ")
	if err != nil {
		t.Fatal(err)
	}
	if res.ID != "MSG1" {
		t.Errorf("ID = %q", res.ID)
	}
	if got := h.client().sent; len(got) != 1 || got[0] != "hola mundo" {
		t.Errorf("enviados = %q", got)
	}
}

func TestSendValidation(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)

	if _, err := h.m.Send(context.Background(), "   \n "); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("vacío: %v", err)
	}
	// 21 runas (con tildes) > máximo 20
	if _, err := h.m.Send(context.Background(), strings.Repeat("á", 21)); err == nil || !strings.Contains(err.Error(), "máximo es 20") {
		t.Errorf("largo: %v", err)
	}
	// 20 runas con tildes: se acepta aunque ocupe más de 20 bytes
	if _, err := h.m.Send(context.Background(), strings.Repeat("á", 20)); err != nil {
		t.Errorf("20 runas: %v", err)
	}
}

func TestSendRejectedStates(t *testing.T) {
	t.Run("sin vincular", func(t *testing.T) {
		h := newHarness(t)
		h.start(t)
		if _, err := h.m.Send(context.Background(), "hola"); !errors.Is(err, ErrNotPaired) {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("vinculando", func(t *testing.T) {
		h := newHarness(t)
		h.start(t)
		_, _ = h.m.Pair(context.Background())
		if _, err := h.m.Send(context.Background(), "hola"); !errors.Is(err, ErrPairingInProgress) {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("desconectado", func(t *testing.T) {
		h := newHarness(t)
		h.start(t)
		h.pairAndConnect(t)
		h.client().dispatch(&events.Disconnected{})
		if _, err := h.m.Send(context.Background(), "hola"); !errors.Is(err, ErrDisconnected) {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("destinatario sin WhatsApp", func(t *testing.T) {
		h := newHarness(t)
		h.onWhatsApp = false
		h.start(t)
		h.pairAndConnect(t)
		_, err := h.m.Send(context.Background(), "hola")
		if err == nil || !strings.Contains(err.Error(), "no tiene WhatsApp") {
			t.Errorf("error = %v", err)
		}
		if s := h.m.Status(); s.Ready() || s.RecipientValid {
			t.Errorf("no debería estar listo: %+v", s)
		}
	})
}

func TestSenderMismatchOnStart(t *testing.T) {
	h := newHarness(t)
	other := types.NewJID("51911111111", types.DefaultUserServer)
	h.nextStoredID = &other
	h.start(t)
	h.client().dispatch(&events.Connected{})

	s := h.m.Status()
	if !s.SenderMismatch || s.SessionNumber != "51911111111" || s.Ready() {
		t.Errorf("estado inesperado: %+v", s)
	}
	_, err := h.m.Send(context.Background(), "hola")
	if err == nil || !strings.Contains(err.Error(), "WA_SENDER") {
		t.Errorf("error = %v", err)
	}
}

func TestStoredSessionConnectsOnStart(t *testing.T) {
	h := newHarness(t)
	own := types.NewJID(sender, types.DefaultUserServer)
	h.nextStoredID = &own
	h.start(t)
	c := h.client()
	waitFor(t, c.IsConnected)
	c.dispatch(&events.Connected{})
	waitFor(t, func() bool { return h.m.Status().Ready() })
}

func TestRemoteLogoutResetsState(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)
	old := h.client()

	old.dispatch(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut})
	waitFor(t, func() bool { return h.numClients() == 2 && h.m.Status().State == StateUnpaired })

	// Los eventos del cliente viejo ya no afectan al estado.
	old.dispatch(&events.Connected{})
	if h.m.Status().Connected {
		t.Error("un evento del cliente viejo cambió el estado")
	}
	// Se puede volver a vincular con el cliente nuevo.
	if _, err := h.m.Pair(context.Background()); err != nil {
		t.Errorf("Pair tras logout remoto: %v", err)
	}
}

func TestLogoutWhenPaired(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)
	old := h.client()

	msg, err := h.m.Logout(context.Background())
	if err != nil || !strings.Contains(msg, "Sesión de WhatsApp cerrada") {
		t.Fatalf("Logout: %q, %v", msg, err)
	}
	if old.logouts != 1 {
		t.Errorf("Logout remoto llamado %d veces", old.logouts)
	}
	if s := h.m.Status(); s.State != StateUnpaired || h.numClients() != 2 {
		t.Errorf("estado inesperado: %+v, clientes=%d", s, h.numClients())
	}
}

func TestLogoutForcesLocalDeleteWhenRemoteFails(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)
	old := h.client()
	old.logoutErr = errors.New("sin conexión")

	msg, err := h.m.Logout(context.Background())
	if err != nil || !strings.Contains(msg, "sesión local") {
		t.Fatalf("Logout: %q, %v", msg, err)
	}
	if old.deletes != 1 {
		t.Errorf("DeleteSession llamado %d veces", old.deletes)
	}
}

func TestPairingTimeoutReturnsToUnpaired(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	if _, err := h.m.Pair(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.client().qrCh <- whatsmeow.QRChannelTimeout
	waitFor(t, func() bool { return h.m.Status().State == StateUnpaired })
}

func TestConcurrentPairCallsShareCode(t *testing.T) {
	h := newHarness(t)
	h.start(t)

	var wg sync.WaitGroup
	codes := make([]string, 5)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := h.m.Pair(context.Background())
			if err != nil {
				t.Errorf("Pair %d: %v", i, err)
				return
			}
			codes[i] = r.Code
		}(i)
	}
	wg.Wait()
	for _, c := range codes[1:] {
		if c != codes[0] {
			t.Fatalf("códigos distintos en llamadas concurrentes: %v", codes)
		}
	}
	if n := h.client().pairCalls; n != 1 {
		t.Errorf("PairPhone se llamó %d veces", n)
	}
}

func TestPurgeOnStartOnlyWithoutSession(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	if n := h.purgeCount(); n != 1 {
		t.Errorf("arranque sin sesión: limpieza llamada %d veces, se esperaba 1", n)
	}

	h2 := newHarness(t)
	own := types.NewJID(sender, types.DefaultUserServer)
	h2.nextStoredID = &own
	h2.start(t)
	if n := h2.purgeCount(); n != 0 {
		t.Errorf("arranque con sesión: limpieza llamada %d veces, se esperaba 0", n)
	}
}

func TestLogoutPurgesData(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)
	before := h.purgeCount()

	msg, err := h.m.Logout(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.purgeCount() != before+1 {
		t.Errorf("la limpieza no se ejecutó al cerrar sesión")
	}
	if !strings.Contains(msg, "Se borraron todos los datos") {
		t.Errorf("mensaje = %q", msg)
	}
}

func TestLogoutReportsPurgeFailure(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)
	h.purgeErr = errors.New("base caída")
	msg, err := h.m.Logout(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "Aviso") {
		t.Errorf("el mensaje debería avisar del fallo de limpieza: %q", msg)
	}
	if h.m.Status().State != StateUnpaired {
		t.Error("la sesión debería quedar cerrada aunque falle la limpieza")
	}
}

func TestRemoteLogoutPurgesData(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.pairAndConnect(t)
	before := h.purgeCount()
	h.client().dispatch(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut})
	waitFor(t, func() bool { return h.purgeCount() == before+1 && h.numClients() == 2 })
}
