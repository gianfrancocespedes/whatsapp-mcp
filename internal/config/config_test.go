package config

import (
	"strings"
	"testing"
)

func validEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":    "postgres://u:p@localhost:5432/db",
		"WA_SENDER":       "51900000001",
		"WA_RECIPIENT":    "51900000002",
		"OAUTH_PASSWORD":  strings.Repeat("x", 32),
		"PUBLIC_BASE_URL": "https://example.up.railway.app/",
	}
}

func load(env map[string]string) (*Config, error) {
	return Load(func(k string) string { return env[k] })
}

func TestLoadValid(t *testing.T) {
	c, err := load(validEnv())
	if err != nil {
		t.Fatalf("error inesperado: %v", err)
	}
	if c.Port != "8080" {
		t.Errorf("Port = %q, se esperaba 8080", c.Port)
	}
	if c.PublicBaseURL != "https://example.up.railway.app" {
		t.Errorf("PublicBaseURL = %q, se esperaba sin barra final", c.PublicBaseURL)
	}
	if c.MCPResourceURL() != "https://example.up.railway.app/mcp" {
		t.Errorf("MCPResourceURL = %q", c.MCPResourceURL())
	}
	if c.MaxMessageLength != 4096 {
		t.Errorf("MaxMessageLength = %d, se esperaba 4096", c.MaxMessageLength)
	}
	if len(c.AllowedRedirectURIs) != 2 {
		t.Errorf("AllowedRedirectURIs = %v, se esperaban solo las 2 de Claude", c.AllowedRedirectURIs)
	}
}

func TestLoadOptional(t *testing.T) {
	env := validEnv()
	env["PORT"] = "9000"
	env["WA_MAX_MESSAGE_LENGTH"] = "100"
	env["OAUTH_EXTRA_REDIRECT_URIS"] = "http://localhost:6274/oauth/callback, http://localhost:6274/oauth/callback/debug"
	c, err := load(env)
	if err != nil {
		t.Fatalf("error inesperado: %v", err)
	}
	if c.Port != "9000" || c.MaxMessageLength != 100 || len(c.AllowedRedirectURIs) != 4 {
		t.Errorf("config inesperada: %+v", c)
	}
}

func TestLoadInvalid(t *testing.T) {
	cases := map[string]struct {
		key, value string
		wantErr    string
	}{
		"sin DATABASE_URL":       {"DATABASE_URL", "", "DATABASE_URL es obligatoria"},
		"remitente con +":        {"WA_SENDER", "+51900000001", "WA_SENDER debe contener solo dígitos"},
		"destinatario con letra": {"WA_RECIPIENT", "51abc", "WA_RECIPIENT debe contener solo dígitos"},
		"mismo número":           {"WA_RECIPIENT", "51900000001", "no pueden ser el mismo número"},
		"contraseña corta":       {"OAUTH_PASSWORD", "corta", "al menos 32 caracteres"},
		"sin contraseña":         {"OAUTH_PASSWORD", "", "OAUTH_PASSWORD es obligatoria"},
		"URL con ruta":           {"PUBLIC_BASE_URL", "https://x.app/mcp", "PUBLIC_BASE_URL debe ser"},
		"URL sin esquema":        {"PUBLIC_BASE_URL", "x.app", "PUBLIC_BASE_URL debe ser"},
		"largo no numérico":      {"WA_MAX_MESSAGE_LENGTH", "mucho", "WA_MAX_MESSAGE_LENGTH"},
		"largo cero":             {"WA_MAX_MESSAGE_LENGTH", "0", "WA_MAX_MESSAGE_LENGTH"},
		"redirect inválida":      {"OAUTH_EXTRA_REDIRECT_URIS", "ftp://x", "OAUTH_EXTRA_REDIRECT_URIS"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := validEnv()
			env[tc.key] = tc.value
			_, err := load(env)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, se esperaba que contuviera %q", err, tc.wantErr)
			}
		})
	}
}
