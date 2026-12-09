// Package mcpserver expone las herramientas de WhatsApp como servidor MCP con
// transporte Streamable HTTP, protegido por tokens OAuth.
package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/assets"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/whatsapp"
)

// WhatsApp es lo que las herramientas necesitan del gestor de WhatsApp.
type WhatsApp interface {
	Send(ctx context.Context, text string) (whatsapp.SendResult, error)
	Status() whatsapp.Status
	Pair(ctx context.Context) (whatsapp.PairResult, error)
	Logout(ctx context.Context) (string, error)
}

const instructions = `Este servidor envía mensajes de WhatsApp a un único destinatario fijo: el propio usuario. ` +
	`No se puede elegir el destinatario. Envía mensajes solo cuando el usuario lo pida o cuando una tarea ` +
	`programada lo indique. Si un envío falla porque WhatsApp no está vinculado, explica al usuario que debe ` +
	`vincularlo con whatsapp_pair; no lo hagas por iniciativa propia.`

// NewHandler devuelve el handler HTTP del endpoint MCP, protegido con Bearer token.
// Si un token falta o no es válido, responde 401 con WWW-Authenticate y resource_metadata.
func NewHandler(wa WhatsApp, verifier auth.TokenVerifier, resourceMetadataURL, version string) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "whatsapp-mcp", Title: "WhatsApp MCP", Version: version,
		Icons: []mcp.Icon{{Source: assets.IconDataURI(), MIMEType: "image/png", Sizes: []string{"250x251"}}}},
		&mcp.ServerOptions{Instructions: instructions})
	addTools(server, wa)

	// Sin estado: cada petición es independiente, así un redespliegue no invalida
	// sesiones MCP abiertas en Claude.
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return auth.RequireBearerToken(verifier, &auth.RequireBearerTokenOptions{ResourceMetadataURL: resourceMetadataURL})(h)
}

// --- entradas y salidas de las herramientas ---

type sendInput struct {
	Text string `json:"text" jsonschema:"Texto del mensaje. Se envía tal cual al WhatsApp del usuario."`
}

type sendOutput struct {
	MessageID string    `json:"message_id"`
	SentAt    time.Time `json:"sent_at"`
}

type emptyInput struct{}

type pairOutput struct {
	Code             string `json:"code"`
	ExpiresInSeconds int    `json:"expires_in_seconds"`
	Reused           bool   `json:"reused"`
}

type logoutOutput struct {
	Message string `json:"message"`
}

func boolPtr(b bool) *bool { return &b }

func textResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

func addTools(s *mcp.Server, wa WhatsApp) {
	mcp.AddTool(s, &mcp.Tool{
		Name:  "send_whatsapp_message",
		Title: "Enviar WhatsApp al usuario",
		Description: "Envía un mensaje de texto por WhatsApp al usuario. El destinatario es fijo (el propio usuario) " +
			"y no se puede cambiar. Úsala cuando el usuario pida que le mandes un WhatsApp o cuando una tarea " +
			"programada necesite avisarle de algo.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in sendInput) (*mcp.CallToolResult, sendOutput, error) {
		res, err := wa.Send(ctx, in.Text)
		if err != nil {
			return nil, sendOutput{}, err
		}
		return textResult("Mensaje enviado por WhatsApp."), sendOutput{MessageID: res.ID, SentAt: res.Timestamp}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "whatsapp_status",
		Title:       "Estado de WhatsApp",
		Description: "Indica si WhatsApp está vinculado y conectado, con qué número, y si hay una vinculación en curso (con su código y el tiempo que le queda).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, func(context.Context, *mcp.CallToolRequest, emptyInput) (*mcp.CallToolResult, whatsapp.Status, error) {
		st := wa.Status()
		return textResult(st.Summary()), st, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:  "whatsapp_pair",
		Title: "Vincular WhatsApp",
		Description: "Inicia la vinculación del número del bot y devuelve un código de emparejamiento de 8 caracteres. " +
			"El usuario debe escribirlo en el teléfono del bot: WhatsApp → Dispositivos vinculados → Vincular un dispositivo → " +
			"Vincular con número de teléfono. Si ya hay una vinculación en curso, devuelve el mismo código. " +
			"Úsala solo cuando el usuario lo pida.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, pairOutput, error) {
		r, err := wa.Pair(ctx)
		if err != nil {
			return nil, pairOutput{}, err
		}
		secs := int(r.ExpiresIn.Seconds())
		msg := fmt.Sprintf("Código de emparejamiento: %s (caduca en unos %d segundos).\n"+
			"En el teléfono del bot: WhatsApp → Dispositivos vinculados → Vincular un dispositivo → "+
			"Vincular con número de teléfono, y escribe el código. Si caduca, vuelve a pedir uno con whatsapp_pair.", r.Code, secs)
		if r.Reused {
			msg = "Ya había una vinculación en curso; este es el mismo código.\n" + msg
		}
		return textResult(msg), pairOutput{Code: r.Code, ExpiresInSeconds: secs, Reused: r.Reused}, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:  "whatsapp_logout",
		Title: "Cerrar sesión de WhatsApp",
		Description: "Cierra la sesión de WhatsApp del bot (o cancela una vinculación en curso), por ejemplo para volver a vincularlo. " +
			"Después no se podrán enviar mensajes hasta vincular de nuevo con whatsapp_pair. Úsala solo cuando el usuario lo pida.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, logoutOutput, error) {
		msg, err := wa.Logout(ctx)
		if err != nil {
			return nil, logoutOutput{}, err
		}
		return textResult(msg), logoutOutput{Message: msg}, nil
	})
}
