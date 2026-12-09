package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/whatsapp"
)

const goodToken = "token-valido"

type fakeWA struct {
	sent    []string
	sendErr error
}

func (f *fakeWA) Send(_ context.Context, text string) (whatsapp.SendResult, error) {
	if f.sendErr != nil {
		return whatsapp.SendResult{}, f.sendErr
	}
	f.sent = append(f.sent, text)
	return whatsapp.SendResult{ID: "MSG1", Timestamp: time.Unix(1700000000, 0)}, nil
}
func (f *fakeWA) Status() whatsapp.Status {
	return whatsapp.Status{State: whatsapp.StateUnpaired, ExpectedSender: "51900000001"}
}
func (f *fakeWA) Pair(context.Context) (whatsapp.PairResult, error) {
	return whatsapp.PairResult{Code: "ABCD-1234", ExpiresIn: 160 * time.Second}, nil
}
func (f *fakeWA) Logout(context.Context) (string, error) { return "Sesión cerrada.", nil }

func verifier(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	if token != goodToken {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{Expiration: time.Now().Add(time.Hour)}, nil
}

const metaURL = "https://example.test/.well-known/oauth-protected-resource"

func newServer(t *testing.T, wa WhatsApp) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(NewHandler(wa, verifier, metaURL, "test"))
	t.Cleanup(ts.Close)
	return ts
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	sess, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   url,
		HTTPClient: &http.Client{Transport: bearer{goodToken}},
	}, nil)
	if err != nil {
		t.Fatalf("conectando: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func call(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return res, sb.String()
}

func TestUnauthorizedAdvertisesMetadata(t *testing.T) {
	ts := newServer(t, &fakeWA{})
	for _, token := range []string{"", "token-falso"} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("token %q: status %d", token, resp.StatusCode)
		}
		if h := resp.Header.Get("WWW-Authenticate"); !strings.Contains(h, `resource_metadata="`+metaURL+`"`) {
			t.Errorf("token %q: WWW-Authenticate = %q", token, h)
		}
	}
}

func TestToolsListed(t *testing.T) {
	s := connect(t, newServer(t, &fakeWA{}).URL)
	res, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"send_whatsapp_message": false, "whatsapp_status": false, "whatsapp_pair": false, "whatsapp_logout": false}
	for _, tool := range res.Tools {
		want[tool.Name] = true
	}
	for name, found := range want {
		if !found {
			t.Errorf("falta la herramienta %s", name)
		}
	}
}

func TestSendTool(t *testing.T) {
	wa := &fakeWA{}
	s := connect(t, newServer(t, wa).URL)
	res, text := call(t, s, "send_whatsapp_message", map[string]any{"text": "hola"})
	if res.IsError || !strings.Contains(text, "enviado") {
		t.Errorf("resultado: %v %q", res.IsError, text)
	}
	if len(wa.sent) != 1 || wa.sent[0] != "hola" {
		t.Errorf("enviados = %v", wa.sent)
	}
}

func TestSendToolErrorIsVisible(t *testing.T) {
	wa := &fakeWA{sendErr: whatsapp.ErrNotPaired}
	s := connect(t, newServer(t, wa).URL)
	res, text := call(t, s, "send_whatsapp_message", map[string]any{"text": "hola"})
	if !res.IsError || !strings.Contains(text, "whatsapp_pair") {
		t.Errorf("se esperaba un error visible con la indicación de whatsapp_pair: %v %q", res.IsError, text)
	}
	if !errors.Is(wa.sendErr, whatsapp.ErrNotPaired) {
		t.Fatal("sanidad")
	}
}

func TestStatusAndPairTools(t *testing.T) {
	s := connect(t, newServer(t, &fakeWA{}).URL)
	if _, text := call(t, s, "whatsapp_status", nil); !strings.Contains(text, "no está vinculado") {
		t.Errorf("status = %q", text)
	}
	res, text := call(t, s, "whatsapp_pair", nil)
	if res.IsError || !strings.Contains(text, "ABCD-1234") {
		t.Errorf("pair = %v %q", res.IsError, text)
	}
	if _, text := call(t, s, "whatsapp_logout", nil); text != "Sesión cerrada." {
		t.Errorf("logout = %q", text)
	}
}
