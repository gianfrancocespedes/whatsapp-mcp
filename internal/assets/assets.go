// Package assets sirve el icono del servidor, que los clientes MCP muestran
// junto al conector. Es el logo de WhatsApp (marca de Meta), usado solo para
// identificar el servicio al que se conecta este proyecto no oficial.
package assets

import (
	_ "embed"
	"encoding/base64"
	"net/http"
)

//go:embed icon.png
var iconPNG []byte

// IconDataURI devuelve el icono como data URI, para declararlo en serverInfo.icons.
func IconDataURI() string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(iconPNG)
}

// Register monta /favicon.ico y /icon.png. Son públicos: los clientes los piden
// sin token para mostrar el icono del conector.
func Register(mux *http.ServeMux) {
	serve := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(iconPNG)
	}
	mux.HandleFunc("GET /favicon.ico", serve)
	mux.HandleFunc("GET /icon.png", serve)
}
