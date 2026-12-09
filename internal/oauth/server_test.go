package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/config"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/db"
	"github.com/gianfrancocespedes/whatsapp-mcp/internal/testutil"
)

const (
	password    = "contraseña-de-prueba-suficientemente-larga-123"
	redirectURI = "https://claude.ai/api/mcp/auth_callback"
	verifier    = "verificador-pkce-de-prueba-con-mas-de-43-caracteres-0123456789"
)

type env struct {
	t   *testing.T
	srv *Server
	ts  *httptest.Server
	hc  *http.Client
	d   *db.DB
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := testutil.OpenTestDB(t, db.Open)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `TRUNCATE oauth_clients CASCADE`); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, d: d}
	mux := http.NewServeMux()
	e.ts = httptest.NewServer(mux)
	t.Cleanup(e.ts.Close)
	cfg := &config.Config{
		OAuthPassword:       password,
		PublicBaseURL:       e.ts.URL,
		AllowedRedirectURIs: []string{redirectURI},
	}
	e.srv = New(cfg, d.Pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	e.srv.failDelay = 0
	e.srv.Register(mux)
	e.hc = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return e
}

func challenge(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (e *env) register(redirects ...string) (*http.Response, map[string]any) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"redirect_uris": redirects, "client_name": "Claude"})
	resp, err := e.hc.Post(e.ts.URL+"/register", "application/json", strings.NewReader(string(body)))
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func (e *env) clientID() string {
	e.t.Helper()
	resp, out := e.register(redirectURI)
	if resp.StatusCode != http.StatusCreated {
		e.t.Fatalf("registro: %d %v", resp.StatusCode, out)
	}
	return out["client_id"].(string)
}

func authzParams(clientID string) url.Values {
	return url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"code_challenge":        {challenge(verifier)},
		"code_challenge_method": {"S256"},
		"state":                 {"estado-xyz"},
	}
}

func (e *env) postAuthorize(params url.Values, pw string) *http.Response {
	e.t.Helper()
	form := url.Values{}
	for k, v := range params {
		form[k] = v
	}
	form.Set("password", pw)
	resp, err := e.hc.PostForm(e.ts.URL+"/authorize", form)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// authorize completa la autorización y devuelve el código.
func (e *env) authorize(clientID string) string {
	e.t.Helper()
	params := authzParams(clientID)
	params.Set("resource", e.ts.URL+"/mcp")
	resp := e.postAuthorize(params, password)
	if resp.StatusCode != http.StatusFound {
		e.t.Fatalf("authorize: %d", resp.StatusCode)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if loc.Query().Get("state") != "estado-xyz" || loc.Query().Get("iss") != e.ts.URL {
		e.t.Fatalf("redirección inesperada: %s", loc)
	}
	return loc.Query().Get("code")
}

func (e *env) token(form url.Values) (int, map[string]any) {
	e.t.Helper()
	resp, err := e.hc.PostForm(e.ts.URL+"/token", form)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *env) exchange(clientID, code, v string) (int, map[string]any) {
	return e.token(url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID},
		"redirect_uri": {redirectURI}, "code_verifier": {v},
	})
}

func (e *env) refresh(clientID, rt string) (int, map[string]any) {
	return e.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {clientID}})
}

func (e *env) verify(token string) error {
	_, err := e.srv.Verifier()(context.Background(), token, nil)
	return err
}

func TestMetadata(t *testing.T) {
	e := newEnv(t)
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		resp, err := http.Get(e.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var prm map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&prm)
		resp.Body.Close()
		if prm["resource"] != e.ts.URL+"/mcp" {
			t.Errorf("%s: resource = %v", path, prm["resource"])
		}
	}
	resp, err := http.Get(e.ts.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var as map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&as)
	if as["issuer"] != e.ts.URL || as["registration_endpoint"] != e.ts.URL+"/register" {
		t.Errorf("metadatos inesperados: %v", as)
	}
	if m, _ := as["code_challenge_methods_supported"].([]any); len(m) != 1 || m[0] != "S256" {
		t.Errorf("code_challenge_methods_supported = %v", as["code_challenge_methods_supported"])
	}
}

func TestRegisterRejectsUnknownRedirect(t *testing.T) {
	e := newEnv(t)
	resp, out := e.register("https://evil.example/callback")
	if resp.StatusCode != http.StatusBadRequest || out["error"] != "invalid_redirect_uri" {
		t.Errorf("respuesta = %d %v", resp.StatusCode, out)
	}
}

func TestFullFlowAndRefreshRotation(t *testing.T) {
	e := newEnv(t)
	cid := e.clientID()

	// La página de autorización se muestra.
	resp, err := e.hc.Get(e.ts.URL + "/authorize?" + authzParams(cid).Encode())
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), `name="password"`) {
		t.Fatalf("GET /authorize: %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Error("falta X-Frame-Options")
	}

	code := e.authorize(cid)
	status, tok := e.exchange(cid, code, verifier)
	if status != http.StatusOK {
		t.Fatalf("canje: %d %v", status, tok)
	}
	access, rt := tok["access_token"].(string), tok["refresh_token"].(string)
	if err := e.verify(access); err != nil {
		t.Fatalf("access token no válido: %v", err)
	}
	if err := e.verify(rt); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("un refresh token no debe servir como access token: %v", err)
	}

	// El código no se puede reutilizar.
	if status, out := e.exchange(cid, code, verifier); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("reutilizar código: %d %v", status, out)
	}

	// Rotación del refresh token.
	status, tok2 := e.refresh(cid, rt)
	if status != http.StatusOK {
		t.Fatalf("refresh: %d %v", status, tok2)
	}
	access2, rt2 := tok2["access_token"].(string), tok2["refresh_token"].(string)
	if err := e.verify(access2); err != nil {
		t.Fatalf("access token rotado no válido: %v", err)
	}

	// Reutilizar el refresh viejo dentro del margen: se rechaza sin revocar la familia.
	if status, _ := e.refresh(cid, rt); status != http.StatusBadRequest {
		t.Errorf("reutilización en margen: %d", status)
	}
	if err := e.verify(access2); err != nil {
		t.Errorf("la familia no debía revocarse dentro del margen: %v", err)
	}

	// Fuera del margen: se revoca toda la familia.
	if _, err := e.d.Pool.Exec(context.Background(),
		`UPDATE oauth_tokens SET revoked_at = now() - interval '5 minutes' WHERE token_hash = $1`, hashToken(rt)); err != nil {
		t.Fatal(err)
	}
	if status, _ := e.refresh(cid, rt); status != http.StatusBadRequest {
		t.Errorf("reutilización fuera de margen: %d", status)
	}
	if err := e.verify(access2); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("la familia debía quedar revocada: %v", err)
	}
	if status, _ := e.refresh(cid, rt2); status != http.StatusBadRequest {
		t.Errorf("el refresh nuevo debía quedar revocado: %d", status)
	}
}

func TestPKCE(t *testing.T) {
	e := newEnv(t)
	cid := e.clientID()

	t.Run("verifier incorrecto", func(t *testing.T) {
		code := e.authorize(cid)
		status, out := e.exchange(cid, code, verifier+"x")
		if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Errorf("%d %v", status, out)
		}
	})
	for name, mutate := range map[string]func(url.Values){
		"plain":         func(v url.Values) { v.Set("code_challenge_method", "plain") },
		"sin challenge": func(v url.Values) { v.Del("code_challenge"); v.Del("code_challenge_method") },
	} {
		t.Run(name, func(t *testing.T) {
			p := authzParams(cid)
			mutate(p)
			resp, err := e.hc.Get(e.ts.URL + "/authorize?" + p.Encode())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			loc, _ := url.Parse(resp.Header.Get("Location"))
			if resp.StatusCode != http.StatusFound || loc.Query().Get("error") != "invalid_request" {
				t.Errorf("%d %s", resp.StatusCode, loc)
			}
		})
	}
}

func TestResourceMismatch(t *testing.T) {
	e := newEnv(t)
	p := authzParams(e.clientID())
	p.Set("resource", "https://otro.example/mcp")
	resp, err := e.hc.Get(e.ts.URL + "/authorize?" + p.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if loc.Query().Get("error") != "invalid_target" {
		t.Errorf("Location = %s", loc)
	}
}

func TestUnknownClientShowsErrorPage(t *testing.T) {
	e := newEnv(t)
	resp, err := e.hc.Get(e.ts.URL + "/authorize?" + authzParams("no-existe").Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
		t.Errorf("%d, Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestLockoutAfterFailures(t *testing.T) {
	e := newEnv(t)
	p := authzParams(e.clientID())
	for i := 0; i < maxFails; i++ {
		if resp := e.postAuthorize(p, "incorrecta"); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("intento %d: %d", i+1, resp.StatusCode)
		}
	}
	// Bloqueado: ni siquiera la contraseña correcta pasa.
	if resp := e.postAuthorize(p, password); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("tras el bloqueo: %d", resp.StatusCode)
	}
}

func TestCorrectPasswordResetsCounter(t *testing.T) {
	e := newEnv(t)
	p := authzParams(e.clientID())
	for i := 0; i < maxFails-1; i++ {
		e.postAuthorize(p, "incorrecta")
	}
	if resp := e.postAuthorize(p, password); resp.StatusCode != http.StatusFound {
		t.Fatalf("contraseña correcta: %d", resp.StatusCode)
	}
	// El contador se reinició: un fallo más no bloquea.
	e.postAuthorize(p, "incorrecta")
	if resp := e.postAuthorize(p, password); resp.StatusCode != http.StatusFound {
		t.Errorf("tras reinicio: %d", resp.StatusCode)
	}
}

func TestVerifierRejectsUnknownToken(t *testing.T) {
	e := newEnv(t)
	if err := e.verify("wamcp_at_inventado"); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("error = %v", err)
	}
}
