// Package oauth implementa un servidor de autorización OAuth 2.1 mínimo para un único
// usuario: metadatos (RFC 8414 y RFC 9728), registro dinámico de clientes (RFC 7591),
// autorización con PKCE S256 y contraseña, emisión y rotación de tokens, y el
// verificador de tokens que usa el endpoint MCP.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/gianfrancocespedes/whatsapp-mcp/internal/config"
)

const (
	codeTTL      = 5 * time.Minute
	accessTTL    = time.Hour
	refreshTTL   = 30 * 24 * time.Hour
	maxFails     = 5
	lockDuration = 15 * time.Minute
	// Si un refresh token rotado se reutiliza dentro de este margen, se rechaza sin
	// revocar la familia: suele ser un reintento legítimo del cliente, no un robo.
	refreshReuseGrace = time.Minute
	maxBodyBytes      = 16 << 10
)

//go:embed templates/authorize.html
var templatesFS embed.FS

var authorizeTmpl = template.Must(template.ParseFS(templatesFS, "templates/authorize.html"))

// Server es el servidor de autorización.
type Server struct {
	cfg       *config.Config
	st        *store
	lim       *limiter
	log       *slog.Logger
	failDelay time.Duration
	// attemptMu serializa la comprobación de contraseñas: los intentos en paralelo
	// se rechazan en lugar de esquivar el retraso y el contador.
	attemptMu sync.Mutex
}

// New crea el servidor de autorización.
func New(cfg *config.Config, pool *pgxpool.Pool, log *slog.Logger) *Server {
	return &Server{
		cfg:       cfg,
		st:        &store{pool: pool},
		lim:       newLimiter(maxFails, lockDuration),
		log:       log.With("component", "oauth"),
		failDelay: 1500 * time.Millisecond,
	}
}

// ResourceMetadataURL es la URL de los metadatos del recurso protegido, que se anuncia
// en el WWW-Authenticate de las respuestas 401 del endpoint MCP.
func (s *Server) ResourceMetadataURL() string {
	return s.cfg.PublicBaseURL + "/.well-known/oauth-protected-resource"
}

// Register monta las rutas OAuth en mux.
func (s *Server) Register(mux *http.ServeMux) {
	prm := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               s.cfg.MCPResourceURL(),
		AuthorizationServers:   []string{s.cfg.PublicBaseURL},
		BearerMethodsSupported: []string{"header"},
	})
	mux.Handle("/.well-known/oauth-protected-resource", prm)
	mux.Handle("/.well-known/oauth-protected-resource/mcp", prm)
	mux.Handle("/.well-known/oauth-authorization-server", cors(http.HandlerFunc(s.handleASMetadata)))
	mux.Handle("/register", cors(http.HandlerFunc(s.handleRegister)))
	mux.Handle("/token", cors(http.HandlerFunc(s.handleToken)))
	mux.HandleFunc("GET /authorize", s.handleAuthorizeGet)
	mux.HandleFunc("POST /authorize", s.handleAuthorizePost)
}

// cors permite que clientes de navegador (p. ej. MCP Inspector) usen los endpoints
// públicos de OAuth. No hay cookies, así que el origen comodín es seguro.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- Metadatos del servidor de autorización (RFC 8414) ---

func (s *Server) handleASMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	base := s.cfg.PublicBaseURL
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         base,
		"authorization_endpoint":                         base + "/authorize",
		"token_endpoint":                                 base + "/token",
		"registration_endpoint":                          base + "/register",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// --- Registro dinámico de clientes (RFC 7591) ---

type registerRequest struct {
	RedirectURIs []string `json:"redirect_uris"`
	ClientName   string   `json:"client_name"`
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req registerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "JSON inválido")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 5 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "se requieren entre 1 y 5 redirect_uris")
		return
	}
	for _, u := range req.RedirectURIs {
		if !slices.Contains(s.cfg.AllowedRedirectURIs, u) {
			s.log.Warn("registro rechazado: redirect_uri no permitida", "redirect_uri", u)
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri no permitida: "+u)
			return
		}
	}
	name := strings.TrimSpace(req.ClientName)
	if name == "" {
		name = "Cliente MCP"
	}
	if len([]rune(name)) > 100 {
		name = string([]rune(name)[:100])
	}

	c := client{ID: randomToken("wamcp_client_"), Name: name, RedirectURIs: req.RedirectURIs}
	if err := s.st.createClient(r.Context(), c); err != nil {
		s.internalError(w, "registrando cliente", err)
		return
	}
	s.log.Info("cliente OAuth registrado", "client_id", c.ID, "client_name", c.Name)
	// Se ignora el token_endpoint_auth_method pedido: todos los clientes son públicos
	// (sin secreto) y la respuesta lo indica, como permite RFC 7591 §3.2.1.
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        time.Now().Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}

// --- Autorización ---

// authzRequest son los parámetros de una petición de autorización ya validados.
type authzRequest struct {
	Client        *client
	RedirectURI   string
	CodeChallenge string
	State         string
	Resource      string
}

// fatalError es un error que no se puede devolver a redirect_uri (cliente o
// redirect_uri inválidos): se muestra en la página.
type fatalError struct{ msg string }

func (e fatalError) Error() string { return e.msg }

// redirectError es un error que se devuelve al cliente en redirect_uri (RFC 6749 §4.1.2.1).
type redirectError struct{ code, desc string }

func (e redirectError) Error() string { return e.code + ": " + e.desc }

// parseAuthz valida los parámetros comunes a GET y POST /authorize.
func (s *Server) parseAuthz(ctx context.Context, v url.Values) (*authzRequest, error) {
	c, err := s.st.getClient(ctx, v.Get("client_id"))
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, fatalError{"El cliente no está registrado. Vuelve a agregar el conector en Claude."}
	}
	redirectURI := v.Get("redirect_uri")
	if redirectURI == "" && len(c.RedirectURIs) == 1 {
		redirectURI = c.RedirectURIs[0]
	}
	if !slices.Contains(c.RedirectURIs, redirectURI) {
		return nil, fatalError{"La redirect_uri no coincide con la registrada por el cliente."}
	}
	a := &authzRequest{Client: c, RedirectURI: redirectURI, State: v.Get("state")}

	if v.Get("response_type") != "code" {
		return a, redirectError{"unsupported_response_type", "solo se admite response_type=code"}
	}
	a.CodeChallenge = v.Get("code_challenge")
	if v.Get("code_challenge_method") != "S256" || !validChallenge(a.CodeChallenge) {
		return a, redirectError{"invalid_request", "PKCE obligatorio: code_challenge con code_challenge_method=S256"}
	}
	// RFC 8707: si el cliente indica el recurso, debe ser este servidor MCP. Si lo
	// omite, se asume este mismo recurso; en ambos casos el token queda ligado a él.
	a.Resource = s.cfg.MCPResourceURL()
	if res := v.Get("resource"); res != "" && strings.TrimRight(res, "/") != a.Resource {
		return a, redirectError{"invalid_target", "resource desconocido: " + res}
	}
	return a, nil
}

type authorizePage struct {
	Fatal, Error                                            string
	ClientName, ClientID, RedirectURI, CodeChallenge, State string
	Resource                                                string
}

func (s *Server) handleAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	a, err := s.parseAuthz(r.Context(), r.URL.Query())
	if s.handleAuthzError(w, r, a, err) {
		return
	}
	s.renderAuthorize(w, http.StatusOK, pageFor(a, ""))
}

func (s *Server) handleAuthorizePost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := r.ParseForm(); err != nil {
		s.renderAuthorize(w, http.StatusBadRequest, authorizePage{Fatal: "Formulario inválido."})
		return
	}
	a, err := s.parseAuthz(r.Context(), r.PostForm)
	if s.handleAuthzError(w, r, a, err) {
		return
	}

	if locked, left := s.lim.locked(); locked {
		s.log.Warn("intento de autorización rechazado: bloqueo activo", "remote", clientIP(r))
		s.renderAuthorize(w, http.StatusTooManyRequests, pageFor(a,
			fmt.Sprintf("Demasiados intentos fallidos. Vuelve a intentarlo en %d minutos.", int(left.Minutes())+1)))
		return
	}
	if !s.attemptMu.TryLock() {
		s.renderAuthorize(w, http.StatusTooManyRequests, pageFor(a, "Hay otro intento en curso. Espera unos segundos y vuelve a intentarlo."))
		return
	}
	ok := subtle.ConstantTimeCompare([]byte(r.PostForm.Get("password")), []byte(s.cfg.OAuthPassword)) == 1
	if !ok {
		time.Sleep(s.failDelay)
		lockedNow := s.lim.fail()
		s.attemptMu.Unlock()
		s.log.Warn("contraseña de autorización incorrecta", "remote", clientIP(r), "client_id", a.Client.ID)
		if lockedNow {
			s.log.Warn("autorización bloqueada por intentos fallidos", "duracion", lockDuration)
		}
		s.renderAuthorize(w, http.StatusUnauthorized, pageFor(a, "Contraseña incorrecta."))
		return
	}
	s.lim.reset()
	s.attemptMu.Unlock()

	code := randomToken("wamcp_code_")
	if err := s.st.createCode(r.Context(), hashToken(code), authCode{
		ClientID:      a.Client.ID,
		RedirectURI:   a.RedirectURI,
		CodeChallenge: a.CodeChallenge,
		Resource:      a.Resource,
	}, time.Now().Add(codeTTL)); err != nil {
		s.internalError(w, "guardando el código de autorización", err)
		return
	}
	s.log.Info("autorización concedida", "client_id", a.Client.ID, "client_name", a.Client.Name)
	redirectWith(w, r, a.RedirectURI, url.Values{"code": {code}, "state": {a.State}, "iss": {s.cfg.PublicBaseURL}})
}

// handleAuthzError responde al error de parseAuthz si lo hay. Devuelve true si respondió.
func (s *Server) handleAuthzError(w http.ResponseWriter, r *http.Request, a *authzRequest, err error) bool {
	if err == nil {
		return false
	}
	var fe fatalError
	var re redirectError
	switch {
	case errors.As(err, &fe):
		s.renderAuthorize(w, http.StatusBadRequest, authorizePage{Fatal: fe.msg})
	case errors.As(err, &re):
		redirectWith(w, r, a.RedirectURI, url.Values{
			"error": {re.code}, "error_description": {re.desc}, "state": {a.State}, "iss": {s.cfg.PublicBaseURL},
		})
	default:
		s.internalError(w, "validando la autorización", err)
	}
	return true
}

func pageFor(a *authzRequest, errMsg string) authorizePage {
	return authorizePage{
		Error:         errMsg,
		ClientName:    a.Client.Name,
		ClientID:      a.Client.ID,
		RedirectURI:   a.RedirectURI,
		CodeChallenge: a.CodeChallenge,
		State:         a.State,
		Resource:      a.Resource,
	}
}

func (s *Server) renderAuthorize(w http.ResponseWriter, status int, p authorizePage) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	if err := authorizeTmpl.Execute(w, p); err != nil {
		s.log.Error("renderizando la página de autorización", "error", err)
	}
}

func redirectWith(w http.ResponseWriter, r *http.Request, base string, params url.Values) {
	u, _ := url.Parse(base) // ya validada contra la lista registrada
	q := u.Query()
	for k, vs := range params {
		if len(vs) > 0 && vs[0] != "" {
			q.Set(k, vs[0])
		}
	}
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// --- Endpoint de tokens ---

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "cuerpo inválido")
		return
	}
	clientID := r.PostForm.Get("client_id")
	if clientID == "" {
		// Algunos clientes envían el client_id por Basic auth aunque no tengan secreto.
		clientID, _, _ = r.BasicAuth()
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		s.tokenFromCode(w, r, clientID)
	case "refresh_token":
		s.tokenFromRefresh(w, r, clientID)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type no soportado")
	}
}

func (s *Server) tokenFromCode(w http.ResponseWriter, r *http.Request, clientID string) {
	f := r.PostForm
	code, verifier := f.Get("code"), f.Get("code_verifier")
	if code == "" || verifier == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "faltan code, code_verifier o client_id")
		return
	}
	ac, err := s.st.consumeCode(r.Context(), hashToken(code))
	if err != nil {
		s.internalError(w, "canjeando el código", err)
		return
	}
	switch {
	case ac == nil:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "código inválido, vencido o ya usado")
		return
	case ac.ClientID != clientID:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "el código pertenece a otro cliente")
		return
	case f.Get("redirect_uri") != "" && f.Get("redirect_uri") != ac.RedirectURI:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri no coincide")
		return
	case !pkceMatches(verifier, ac.CodeChallenge):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier no coincide (PKCE)")
		return
	case f.Get("resource") != "" && strings.TrimRight(f.Get("resource"), "/") != ac.Resource:
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource no coincide")
		return
	}
	s.issue(w, r, clientID, ac.Resource, randomToken(""), "")
}

func (s *Server) tokenFromRefresh(w http.ResponseWriter, r *http.Request, clientID string) {
	raw := r.PostForm.Get("refresh_token")
	if raw == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "faltan refresh_token o client_id")
		return
	}
	hash := hashToken(raw)
	rec, err := s.st.getToken(r.Context(), hash, "refresh")
	if err != nil {
		s.internalError(w, "leyendo el refresh token", err)
		return
	}
	switch {
	case rec == nil || rec.ClientID != clientID:
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token inválido")
		return
	case rec.RevokedAt != nil:
		if time.Since(*rec.RevokedAt) > refreshReuseGrace {
			// Reutilización de un token ya rotado: posible robo. Se revoca toda la cadena.
			s.log.Warn("reutilización de refresh token detectada; se revoca la familia", "client_id", clientID)
			if err := s.st.revokeFamily(r.Context(), rec.FamilyID); err != nil {
				s.internalError(w, "revocando la familia de tokens", err)
				return
			}
		}
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token revocado")
		return
	case time.Now().After(rec.ExpiresAt):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token vencido")
		return
	case r.PostForm.Get("resource") != "" && strings.TrimRight(r.PostForm.Get("resource"), "/") != rec.Resource:
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "resource no coincide")
		return
	}
	s.issue(w, r, clientID, rec.Resource, rec.FamilyID, hash)
}

// issue emite un access token y un refresh token. Si oldRefreshHash no está vacío,
// es una rotación: el refresh token anterior se revoca en la misma transacción.
func (s *Server) issue(w http.ResponseWriter, r *http.Request, clientID, resource, familyID, oldRefreshHash string) {
	now := time.Now()
	access, refresh := randomToken("wamcp_at_"), randomToken("wamcp_rt_")
	rows := []tokenRow{
		{Hash: hashToken(access), Kind: "access", ClientID: clientID, Resource: resource, FamilyID: familyID, ExpiresAt: now.Add(accessTTL)},
		{Hash: hashToken(refresh), Kind: "refresh", ClientID: clientID, Resource: resource, FamilyID: familyID, ExpiresAt: now.Add(refreshTTL)},
	}
	if oldRefreshHash == "" {
		if err := s.st.issueTokens(r.Context(), rows...); err != nil {
			s.internalError(w, "emitiendo tokens", err)
			return
		}
	} else {
		ok, err := s.st.rotateRefresh(r.Context(), oldRefreshHash, rows...)
		if err != nil {
			s.internalError(w, "rotando el refresh token", err)
			return
		}
		if !ok {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token ya utilizado")
			return
		}
	}
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessTTL.Seconds()),
		"refresh_token": refresh,
	})
}

// --- Verificación de tokens para el endpoint MCP ---

// Verifier devuelve el verificador de access tokens para auth.RequireBearerToken.
func (s *Server) Verifier() auth.TokenVerifier {
	return func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		rec, err := s.st.getToken(ctx, hashToken(token), "access")
		if err != nil {
			return nil, fmt.Errorf("verificando el token: %w", err)
		}
		if rec == nil || rec.RevokedAt != nil || time.Now().After(rec.ExpiresAt) {
			return nil, fmt.Errorf("%w: token desconocido, revocado o vencido", auth.ErrInvalidToken)
		}
		if rec.Resource != s.cfg.MCPResourceURL() {
			return nil, fmt.Errorf("%w: el token no es para este recurso", auth.ErrInvalidToken)
		}
		return &auth.TokenInfo{Expiration: rec.ExpiresAt, UserID: rec.ClientID}, nil
	}
}

// --- utilidades ---

func randomToken(prefix string) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand no falla en sistemas soportados
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// validChallenge comprueba el formato de un code_challenge S256 (43 caracteres base64url).
func validChallenge(c string) bool {
	if len(c) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(c)
	return err == nil
}

func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func clientIP(r *http.Request) string {
	if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
		return strings.TrimSpace(strings.Split(xf, ",")[0])
	}
	return r.RemoteAddr
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func (s *Server) internalError(w http.ResponseWriter, what string, err error) {
	s.log.Error("error interno de OAuth", "op", what, "error", err)
	writeOAuthError(w, http.StatusInternalServerError, "server_error", "error interno")
}
