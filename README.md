# 📱 whatsapp-mcp

**Un servidor MCP que permite a un agente de IA enviarte mensajes de WhatsApp.**

[MCP (Model Context Protocol)](https://modelcontextprotocol.io) es un estándar abierto para conectar agentes de IA con herramientas externas. Por eso este servidor no depende de un agente concreto: funciona con cualquier cliente MCP que soporte el transporte **Streamable HTTP** con **OAuth**, como Claude, ChatGPT, Cursor o MCP Inspector.

💡 **Ejemplo de uso:** un agente revisa tu correo cada mañana y, si encuentra algo urgente, te avisa por WhatsApp.

🧱 **Tecnologías:** Go, [whatsmeow](https://github.com/tulir/whatsmeow), PostgreSQL y OAuth 2.1 propio.

☁️ **Despliegue:** funciona en cualquier servidor o plataforma que ejecute Docker y tenga PostgreSQL (un VPS, Railway, Render, Fly.io, etc.). Más abajo hay una guía paso a paso para Railway, como ejemplo.

> ℹ️ Proyecto **no oficial**, sin relación con WhatsApp ni con Meta. WhatsApp y su logo son marcas de Meta Platforms, Inc.; el logo se usa solo para identificar el servicio al que se conecta.

## 📑 Índice

- [✨ Cómo funciona](#-cómo-funciona)
- [🧰 Herramientas MCP](#-herramientas-mcp)
- [🌐 Endpoints](#-endpoints)
- [🔧 Variables de entorno](#-variables-de-entorno)
- [💻 Desarrollo local](#-desarrollo-local)
- [🚀 Despliegue](#-despliegue)
- [🤖 Conectarlo a tu agente](#-conectarlo-a-tu-agente)
- [🧯 Problemas frecuentes](#-problemas-frecuentes)
- [🔐 Seguridad](#-seguridad)

## ✨ Cómo funciona

```
 🤖 Agente de IA ──(MCP + OAuth)──▶ 🖥️ whatsapp-mcp ──▶ 📱 WhatsApp del bot ──▶ 📲 Tu WhatsApp
```

- 🔒 **Remitente y destinatario fijos.** El número del bot y tu número se configuran con variables de entorno. El agente solo decide el texto, así que no puede escribirle a nadie más.
- 🔗 **Vinculación sin QR.** El agente te da un código de 8 caracteres y lo escribes en el teléfono del bot.
- 📄 **Diseño completo:** las decisiones técnicas están en [propuesta.md](propuesta.md).

## 🧰 Herramientas MCP

Son las acciones que el agente puede usar:

| Herramienta | Qué hace |
|---|---|
| `send_whatsapp_message` | Envía un texto a tu WhatsApp. |
| `whatsapp_status` | Muestra si el bot está vinculado y conectado, y si hay una vinculación en curso. |
| `whatsapp_pair` | Devuelve el código de 8 caracteres para vincular el teléfono del bot. Si se repite la llamada mientras el código sigue vigente, devuelve el mismo. |
| `whatsapp_logout` | Cierra la sesión de WhatsApp o cancela la vinculación en curso, y borra todos los datos de WhatsApp guardados en el servidor. |

## 🌐 Endpoints

| Ruta | Uso |
|---|---|
| `/mcp` | Endpoint MCP (Streamable HTTP). Requiere token OAuth. |
| `/.well-known/oauth-protected-resource`, `/.well-known/oauth-authorization-server` | Metadatos OAuth, para que el cliente MCP descubra cómo autorizarse. |
| `/register`, `/authorize`, `/token` | Servidor OAuth: registro de clientes, página de contraseña y emisión de tokens. |
| `/health` | Healthcheck para la plataforma de despliegue. Solo depende de la base de datos. |
| `/health/whatsapp` | 200 si se puede enviar y 503 si no. Pensado para monitoreo externo. |
| `/favicon.ico`, `/icon.png` | Icono del servidor, para que los clientes lo muestren junto al conector. |

## 🔧 Variables de entorno

| Variable | Obligatoria | Descripción |
|---|---|---|
| `DATABASE_URL` | ✅ | Conexión a PostgreSQL. |
| `WA_SENDER` | ✅ | Número del bot, con código de país y sin `+` (p. ej. `51987654321`). |
| `WA_RECIPIENT` | ✅ | Tu número, con el mismo formato. |
| `OAUTH_PASSWORD` | ✅ | Contraseña de la página de autorización. **Mínimo 32 caracteres**; genérala con `openssl rand -base64 24`. |
| `PUBLIC_BASE_URL` | ✅ | URL pública, sin barra final (p. ej. `https://mi-app.up.railway.app`). |
| `PORT` | — | Puerto de escucha (por defecto `8080`; muchas plataformas lo inyectan). |
| `WA_MAX_MESSAGE_LENGTH` | — | Largo máximo de un mensaje (por defecto `4096`). |
| `OAUTH_EXTRA_REDIRECT_URIS` | — | Redirect URIs adicionales, separadas por comas. **Solo para pruebas locales**; vacía en producción. |

## 💻 Desarrollo local

**Requisitos:** Go 1.26 y Docker.

1. **Levanta PostgreSQL y crea tu `.env`:**

   ```sh
   docker compose up -d --wait      # Postgres en localhost:55432 (bases whatsapp y whatsapp_test)
   cp .env.example .env             # y completa OAUTH_PASSWORD y los números
   ```

2. **Arranca el servidor** cargando las variables de `.env` en tu shell. En Git Bash:

   ```sh
   set -a; source .env; set +a
   go run ./cmd/server
   ```

3. **Ejecuta los tests.** Los de integración usan `TEST_DATABASE_URL`; si no está definida, se omiten:

   ```sh
   TEST_DATABASE_URL="postgres://whatsapp:whatsapp@localhost:55432/whatsapp_test?sslmode=disable" go test ./...
   ```

### 🔍 Probar con MCP Inspector

[MCP Inspector](https://github.com/modelcontextprotocol/inspector) es un cliente MCP de prueba que corre en tu navegador.

1. Pon en `.env` los valores `PUBLIC_BASE_URL=http://localhost:8080` y `OAUTH_EXTRA_REDIRECT_URIS=http://localhost:6274/oauth/callback`, y arranca el servidor.
2. Ejecuta `npx @modelcontextprotocol/inspector`. Elige el transporte **Streamable HTTP**, la URL `http://localhost:8080/mcp` y pulsa **Connect**.
3. Se abrirá la página de autorización: escribe `OAUTH_PASSWORD`.
4. Llama a `whatsapp_pair` y escribe el código en el teléfono del bot ([cómo hacerlo](#-conectarlo-a-tu-agente)). Después, prueba `whatsapp_status` y `send_whatsapp_message`.

## 🚀 Despliegue

Puedes desplegarlo donde prefieras. Lo único que necesita es:

- 🐳 **Ejecutar la imagen Docker** del `Dockerfile` (o el binario compilado con `go build ./cmd/server`).
- 🐘 **Una base PostgreSQL** accesible con `DATABASE_URL`.
- 🔒 **Una URL pública con HTTPS,** que es la que va en `PUBLIC_BASE_URL`. Los clientes MCP exigen HTTPS; si tu servidor no lo da, ponle delante un proxy como Caddy o Nginx.
- 1️⃣ **Una sola instancia siempre encendida:** sin réplicas ni «dormir» el servicio, porque se cae la conexión con WhatsApp. Si dos instancias coinciden, el advisory lock de PostgreSQL impide que ambas usen la sesión.
- ❤️ **Opcional:** usar `/health` como healthcheck.

### Ejemplo con Railway

1. 📦 **Crea el proyecto:** *New Project → Deploy from GitHub repo* y elige este repositorio. Railway detecta el `Dockerfile` y construye la imagen con él.
2. 🐘 **Añade PostgreSQL:** dentro del proyecto, *New → Database → PostgreSQL*.
3. 🌍 **Genera el dominio público:** en el servicio del backend, *Settings → Networking → Generate Domain*. Railway ya lo da con HTTPS.
4. 🔧 **Configura las variables** en *Variables* del servicio del backend:
   - `DATABASE_URL` = `${{Postgres.DATABASE_URL}}` (referencia al servicio de Postgres).
   - `PUBLIC_BASE_URL` = `https://${{RAILWAY_PUBLIC_DOMAIN}}`.
   - `WA_SENDER`, `WA_RECIPIENT` y `OAUTH_PASSWORD`.
   - `RAILWAY_DEPLOYMENT_OVERLAP_SECONDS` = `0` y `RAILWAY_DEPLOYMENT_DRAINING_SECONDS` = `20`, para que dos versiones no usen la misma sesión a la vez. Aunque esto fallara, el advisory lock de PostgreSQL lo impide.
   - `OAUTH_EXTRA_REDIRECT_URIS` **no** se define en producción.
5. ⚙️ **Ajusta el servicio** en *Settings*:
   - **Serverless / App Sleeping: desactivado.** Si el servicio se duerme, se cae la conexión con WhatsApp.
   - **Replicas: 1.** Nunca más de una.
   - **Healthcheck Path:** `/health`.
   - **Restart Policy:** *On Failure*.

   > ℹ️ El repositorio no usa `railway.json`: Railway marcó «Config as Code» como obsoleto (deja de aplicarse el 1 de enero de 2027), así que estos ajustes se hacen en el panel y con variables.

6. ✅ **Despliega y comprueba:** `https://<tu-dominio>/health` debe responder `200`. `/health/whatsapp` responderá `503` hasta que vincules WhatsApp.

## 🤖 Conectarlo a tu agente

En cualquier cliente MCP el proceso es el mismo:

1. Agrega el servidor con la URL `https://<tu-dominio>/mcp`.
2. Autorízalo escribiendo `OAUTH_PASSWORD` en la página que se abre.
3. Pide al agente que vincule WhatsApp y escribe el código en el teléfono del bot.

### Ejemplo con Claude

1. 🔌 **Agrega el conector:** en Claude, *Settings → Connectors → Add custom connector*, con la URL `https://<tu-dominio>/mcp`.
2. 🔑 **Autoriza:** pulsa **Connect**. Se abrirá la página de autorización del servidor; escribe `OAUTH_PASSWORD`. Solo se hace una vez, porque Claude renueva los tokens solo.
3. 🔗 **Vincula WhatsApp:** pídele a Claude «vincula WhatsApp». Te dará un código de 8 caracteres.
   - En el teléfono del bot: *WhatsApp → Dispositivos vinculados → Vincular un dispositivo → Vincular con número de teléfono*, y escribe el código.
   - ⏱️ El código caduca en unos 2–3 minutos. Si caduca, pide otro.
4. 💬 **Prueba:** «mándame un WhatsApp que diga hola».
5. ⏰ **Alertas automáticas:** crea una tarea programada en Claude (por ejemplo, la revisión diaria de Gmail) cuyas instrucciones digan que use `send_whatsapp_message` cuando encuentre algo importante.

## 🧯 Problemas frecuentes

| Síntoma | Causa y solución |
|---|---|
| `/health/whatsapp` responde 503 con «sin vincular» | No hay sesión. Vincula con `whatsapp_pair`. |
| El código no funciona en el teléfono | Probablemente caducó. Pide otro con `whatsapp_pair` y escríbelo enseguida. Comprueba también que lo escribes en el teléfono del número `WA_SENDER`. |
| En los logs aparece «la sesión de WhatsApp se cerró desde el teléfono» | Se desvinculó desde el teléfono, o el teléfono del bot pasó unas dos semanas sin conectarse. Vuelve a vincular. |
| En los logs aparece «otra conexión reemplazó esta sesión» | Hay dos instancias o dos despliegues usando la misma sesión. Revisa que haya 1 réplica y el solapamiento esté en 0. |
| «la sesión vinculada no corresponde a WA_SENDER» | Se vinculó otro número. Usa `whatsapp_logout` y luego `whatsapp_pair`. |
| «el número destinatario no tiene WhatsApp» | Revisa `WA_RECIPIENT`: código de país, sin `+` y sin espacios. |
| «Demasiados intentos fallidos» en la página de autorización | Tras 5 contraseñas incorrectas seguidas, la página se bloquea 15 minutos. Espera, o redespliega para reiniciar el contador. |
| El agente pide reconectar el conector | Los tokens se revocaron, por ejemplo si se detectó la reutilización de un refresh token. Vuelve a conectar y escribe la contraseña. |

## 🔐 Seguridad

- ⚠️ **Riesgo de bloqueo:** whatsmeow no es una librería oficial y WhatsApp puede bloquear el número. Usa un **número secundario dedicado**, nunca el personal.
- 🙈 **Sin secretos en el repositorio:** todo va en variables de entorno.
- 🔑 **Tokens:** los tokens y códigos OAuth se guardan solo como hash SHA-256.
- 📉 **Datos de WhatsApp mínimos:** no se descarga el historial de chats al vincular, y whatsmeow nunca guarda el texto de los mensajes. Sí se guardan la sesión, las claves de cifrado y los contactos que sincroniza WhatsApp.
- 🧹 **Limpieza al cerrar sesión:** al cerrar la sesión (con `whatsapp_logout`, desde el teléfono o por WhatsApp) se vacían todas las tablas de whatsmeow salvo la de versión del esquema. Las de OAuth se conservan, así los agentes conectados siguen autorizados.
- 🕶️ **Endpoints públicos:** los healthchecks no exponen números de teléfono ni códigos.
