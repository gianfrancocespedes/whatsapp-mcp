package whatsapp

import (
	"context"
	"fmt"
	"log/slog"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"

	"database/sql"
)

// waClient es el subconjunto de *whatsmeow.Client que usa el Manager.
// Existe para poder probar la máquina de estados con un cliente falso.
type waClient interface {
	Connect() error
	Disconnect()
	IsConnected() bool
	AddEventHandler(handler whatsmeow.EventHandler) uint32
	GetQRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error)
	PairPhone(ctx context.Context, phone string, showPushNotification bool, clientType whatsmeow.PairClientType, clientDisplayName string) (string, error)
	IsOnWhatsApp(ctx context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error)
	SendMessage(ctx context.Context, to types.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	Logout(ctx context.Context) error
	// StoredID devuelve el JID de la sesión guardada, o nil si no hay sesión.
	StoredID() *types.JID
	// DeleteSession borra la sesión guardada localmente.
	DeleteSession(ctx context.Context) error
}

// clientFactory crea un cliente sobre la sesión guardada o, si no hay, sobre un dispositivo nuevo.
type clientFactory func(ctx context.Context) (waClient, error)

type realClient struct{ *whatsmeow.Client }

func (c realClient) StoredID() *types.JID                    { return c.Store.ID }
func (c realClient) DeleteSession(ctx context.Context) error { return c.Store.Delete(ctx) }

// NewStore prepara el sqlstore de whatsmeow sobre db (dialecto postgres) y aplica sus migraciones.
func NewStore(ctx context.Context, db *sql.DB, log *slog.Logger) (*sqlstore.Container, error) {
	// Nombre con el que el bot aparece en "Dispositivos vinculados" del teléfono.
	store.SetOSInfo("WhatsApp MCP", [3]uint32{1, 0, 0})
	container := sqlstore.NewWithDB(db, "postgres", newWALogger(log, "store"))
	if err := container.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("migrando el sqlstore de whatsmeow: %w", err)
	}
	return container, nil
}

// realFactory devuelve una clientFactory que usa el sqlstore real.
func realFactory(container *sqlstore.Container, log *slog.Logger) clientFactory {
	return func(ctx context.Context) (waClient, error) {
		device, err := container.GetFirstDevice(ctx)
		if err != nil {
			return nil, fmt.Errorf("leyendo la sesión de WhatsApp: %w", err)
		}
		cli := whatsmeow.NewClient(device, newWALogger(log, "client"))
		// No se descarga el historial de chats que el teléfono envía al vincular: el bot
		// solo envía a un destinatario fijo y no necesita conversaciones, contactos ni
		// claves de otros chats. whatsmeow sigue confirmando la recepción al teléfono.
		cli.ManualHistorySyncDownload = true
		return realClient{cli}, nil
	}
}
