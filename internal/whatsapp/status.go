package whatsapp

import (
	"fmt"
	"strings"
)

// Status es una foto del estado de WhatsApp.
type Status struct {
	State                State  `json:"state"`
	Connected            bool   `json:"connected"`
	ExpectedSender       string `json:"expected_sender"`
	SessionNumber        string `json:"session_number,omitempty"`
	SenderMismatch       bool   `json:"sender_mismatch"`
	RecipientChecked     bool   `json:"recipient_checked"`
	RecipientValid       bool   `json:"recipient_valid"`
	PairingCode          string `json:"pairing_code,omitempty"`
	CodeExpiresInSeconds int    `json:"code_expires_in_seconds,omitempty"`
}

// Ready indica si se puede enviar: vinculado, conectado, remitente correcto y destinatario válido.
func (s Status) Ready() bool {
	return s.State == StatePaired && s.Connected && !s.SenderMismatch && s.RecipientChecked && s.RecipientValid
}

// Problems enumera lo que impide enviar, sin datos personales (apto para /health/whatsapp).
func (s Status) Problems() []string {
	var p []string
	switch s.State {
	case StateWaitingLock:
		p = append(p, "esperando el lock de instancia")
	case StateUnpaired:
		p = append(p, "sin vincular")
	case StatePairing:
		p = append(p, "vinculación en curso")
	}
	if s.State == StatePaired {
		if !s.Connected {
			p = append(p, "desconectado")
		}
		if s.SenderMismatch {
			p = append(p, "la sesión no corresponde a WA_SENDER")
		}
		if s.Connected && !s.RecipientChecked {
			p = append(p, "destinatario sin verificar")
		}
		if s.RecipientChecked && !s.RecipientValid {
			p = append(p, "el destinatario no tiene WhatsApp")
		}
	}
	return p
}

// Summary describe el estado en una frase para el usuario.
func (s Status) Summary() string {
	switch s.State {
	case StateWaitingLock:
		return "El servidor todavía no controla la sesión de WhatsApp (está arrancando u otra instancia la tiene). Reintenta en unos segundos."
	case StateUnpaired:
		return "WhatsApp no está vinculado. Usa whatsapp_pair para obtener un código de emparejamiento."
	case StatePairing:
		return fmt.Sprintf("Vinculación en curso. Código %s, caduca en %d s. Escríbelo en el teléfono del bot: Dispositivos vinculados → Vincular un dispositivo → Vincular con número de teléfono.",
			s.PairingCode, s.CodeExpiresInSeconds)
	}
	if s.Ready() {
		return fmt.Sprintf("WhatsApp vinculado y conectado con el número %s. Listo para enviar.", s.SessionNumber)
	}
	return fmt.Sprintf("WhatsApp vinculado con el número %s, pero con problemas: %s.", s.SessionNumber, strings.Join(s.Problems(), "; "))
}

// Status devuelve el estado actual.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Status{
		State:            m.state,
		Connected:        m.connected,
		ExpectedSender:   m.opts.Sender,
		SessionNumber:    m.sessionUser,
		SenderMismatch:   m.senderMismatch,
		RecipientChecked: m.recipientChecked,
		RecipientValid:   m.recipientChecked && !m.recipientInvalid,
	}
	if !m.started {
		s.State = StateWaitingLock
	}
	if s.State == StatePairing {
		s.PairingCode = m.code
		if left := m.codeExpires.Sub(m.now()); left > 0 {
			s.CodeExpiresInSeconds = int(left.Seconds())
		}
	}
	return s
}
