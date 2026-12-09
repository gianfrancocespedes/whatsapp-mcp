// Package config lee y valida la configuración del servidor desde variables de entorno.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Redirect URIs de Claude permitidas siempre en el registro dinámico de clientes.
var claudeRedirectURIs = []string{
	"https://claude.ai/api/mcp/auth_callback",
	"https://claude.com/api/mcp/auth_callback",
}

const (
	defaultPort             = "8080"
	defaultMaxMessageLength = 4096
	minPasswordLength       = 32
)

// Config contiene toda la configuración del servidor.
type Config struct {
	Port             string
	DatabaseURL      string
	WASender         string // número del bot, solo dígitos, con código de país
	WARecipient      string // número del usuario, solo dígitos, con código de país
	OAuthPassword    string
	PublicBaseURL    string // sin barra final, p. ej. https://x.up.railway.app
	MaxMessageLength int
	// Redirect URIs aceptadas en el registro dinámico (las de Claude más las extra).
	AllowedRedirectURIs []string
}

// MCPResourceURL es el identificador del recurso protegido (RFC 8707).
func (c *Config) MCPResourceURL() string { return c.PublicBaseURL + "/mcp" }

// Load lee la configuración usando getenv (normalmente os.Getenv).
// Devuelve un error que enumera todos los problemas encontrados.
func Load(getenv func(string) string) (*Config, error) {
	var errs []error
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	required := func(k string) string {
		v := get(k)
		if v == "" {
			errs = append(errs, fmt.Errorf("%s es obligatoria", k))
		}
		return v
	}

	c := &Config{
		Port:          get("PORT"),
		DatabaseURL:   required("DATABASE_URL"),
		WASender:      required("WA_SENDER"),
		WARecipient:   required("WA_RECIPIENT"),
		OAuthPassword: getenv("OAUTH_PASSWORD"), // sin TrimSpace: la contraseña se usa tal cual
		PublicBaseURL: strings.TrimRight(required("PUBLIC_BASE_URL"), "/"),
	}
	if c.Port == "" {
		c.Port = defaultPort
	}

	for k, v := range map[string]string{"WA_SENDER": c.WASender, "WA_RECIPIENT": c.WARecipient} {
		if v != "" && !isDigits(v) {
			errs = append(errs, fmt.Errorf("%s debe contener solo dígitos, con código de país y sin '+'", k))
		}
	}
	if c.WASender != "" && c.WASender == c.WARecipient {
		errs = append(errs, errors.New("WA_SENDER y WA_RECIPIENT no pueden ser el mismo número"))
	}

	switch {
	case c.OAuthPassword == "":
		errs = append(errs, errors.New("OAUTH_PASSWORD es obligatoria"))
	case len(c.OAuthPassword) < minPasswordLength:
		errs = append(errs, fmt.Errorf("OAUTH_PASSWORD debe tener al menos %d caracteres", minPasswordLength))
	}

	if c.PublicBaseURL != "" {
		u, err := url.Parse(c.PublicBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, errors.New("PUBLIC_BASE_URL debe ser una URL http(s) sin ruta, p. ej. https://mi-app.up.railway.app"))
		}
	}

	c.MaxMessageLength = defaultMaxMessageLength
	if v := get("WA_MAX_MESSAGE_LENGTH"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			errs = append(errs, errors.New("WA_MAX_MESSAGE_LENGTH debe ser un entero positivo"))
		} else {
			c.MaxMessageLength = n
		}
	}

	c.AllowedRedirectURIs = append([]string{}, claudeRedirectURIs...)
	for _, raw := range strings.Split(get("OAUTH_EXTRA_REDIRECT_URIS"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("OAUTH_EXTRA_REDIRECT_URIS contiene una URL inválida: %q", raw))
			continue
		}
		c.AllowedRedirectURIs = append(c.AllowedRedirectURIs, raw)
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
