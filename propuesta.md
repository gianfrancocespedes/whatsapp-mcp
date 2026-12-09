# Servidor MCP de WhatsApp para Claude — Consideraciones del proyecto

## 1. Objetivo

Permitir que Claude envíe mensajes de WhatsApp al usuario cuando se le indique, ya sea desde una conversación o desde una tarea programada (por ejemplo, la revisión diaria de Gmail que avisa cuando hay algo importante).

Claude no envía mensajes por iniciativa propia: siempre lo hace como respuesta a una instrucción o a una tarea programada que invoca el conector.

## 2. Decisiones tomadas

| Tema | Decisión | Motivo |
|---|---|---|
| Lenguaje | **Go** | Binario liviano, bajo consumo, SDK oficial de MCP para Go y experiencia previa con whatsmeow. |
| Descartados | n8n y Node.js | n8n añade una capa innecesaria y empuja a la API oficial con sus restricciones. Node es válido, pero no aporta ventaja frente a Go en este caso. |
| Canal | **WhatsApp** (no Telegram) | Preferencia personal, aunque Telegram encajaría sin restricciones ni riesgo de baneo. |
| Librería WhatsApp | **whatsmeow** | Librería de referencia en Go, mantenida activamente y usada en producción por los puentes de mautrix. Más estable que Baileys. |
| API oficial de WhatsApp | No se usa | Ventana de 24 h y plantillas aprobadas para mensajes iniciados por el negocio. |
| Transporte MCP | **Streamable HTTP** | Es el transporte que usa Claude para conectores remotos. |
| Autenticación MCP | **OAuth 2.0** implementado en el mismo backend | Opción oficial y disponible para todos los planes. Los headers con token fijo están en beta y limitados a ciertas organizaciones. |
| Vinculación WhatsApp | **Código de emparejamiento** (`PairPhone`), **solicitable desde el MCP** | Más cómodo que escanear un QR: el código de 8 caracteres se pide desde Claude (o se lee en los logs) y se escribe en el teléfono. |
| Persistencia | **PostgreSQL** para todo | Sesión de whatsmeow y datos de OAuth en una sola base. El contenedor queda sin estado. |
| Driver de PostgreSQL | **pgx** (vía `stdlib` + `sqlstore.NewWithDB`) | `lib/pq` está en modo mantenimiento y su propio README recomienda pgx. pgx tiene más rendimiento, desarrollo activo y mejor soporte de tipos. |
| Hosting | **Railway** | URL pública con HTTPS en el puerto 443 y Postgres administrado. |
| Remitente y destinatario | **Fijos**, por variables de entorno | Limita el alcance: el servidor solo puede escribir desde un número y hacia un número. |
| Rate limit | Fuera de alcance por ahora | Se evaluará más adelante. |
| Healthcheck | **Sí, dividido**: `/health` (Railway, solo base de datos) y `/health/whatsapp` (monitoreo externo) | El servidor debe poder desplegarse sin WhatsApp vinculado; el estado de WhatsApp se monitorea aparte. |
| Instancias | **Una sola**, garantizada con advisory lock de PostgreSQL | Dos instancias con la misma sesión de WhatsApp se pisan entre sí (por ejemplo, durante un redespliegue). |

## 3. Arquitectura

```
Claude (conversación o tarea programada)
        │  Streamable HTTP + OAuth 2.0
        ▼
Backend en Go (Railway)
  ├── Servidor MCP ───────── herramientas: enviar mensaje, estado y vinculación de WhatsApp
  ├── Servidor OAuth ─────── registro, autorización, tokens
  ├── Cliente whatsmeow ──── conexión persistente con WhatsApp
  ├── /health ────────────── base de datos (healthcheck de Railway)
  └── /health/whatsapp ───── estado de WhatsApp (monitoreo externo)
        │
        ▼
PostgreSQL (Railway) ─── sesión WhatsApp + datos OAuth
        │
        ▼
WhatsApp (número secundario) ──► WhatsApp del usuario
```

## 4. Componentes

### 4.1 Servidor MCP
- SDK oficial de MCP para Go, con transporte Streamable HTTP.
- Herramientas iniciales (nombres propuestos):

| Herramienta | Función |
|---|---|
| `send_whatsapp_message` | Envía un mensaje de texto. **Solo recibe el texto**: el destinatario no es un parámetro, se toma de la configuración. |
| `whatsapp_status` | Indica si WhatsApp está vinculado y conectado, y con qué número. Si hay una vinculación en curso, lo indica junto con el tiempo que le queda al código. |
| `whatsapp_pair` | Inicia la vinculación y devuelve el código de emparejamiento de 8 caracteres para escribirlo en el teléfono. |
| `whatsapp_logout` | Cierra la sesión actual de WhatsApp, por ejemplo para re-vincular. |

- Si WhatsApp no está conectado, `send_whatsapp_message` debe devolver un error claro que indique usar `whatsapp_pair`, y no fallar en silencio.
- `send_whatsapp_message` valida el texto antes de enviarlo: rechaza el texto vacío o solo con espacios, y el que supere el máximo configurado en `WA_MAX_MESSAGE_LENGTH` (por defecto 4096 caracteres). En ambos casos devuelve un error claro.
- Todas las herramientas están protegidas por el mismo OAuth: solo quien completó la autorización puede vincular o desvincular el número.

### 4.2 Servidor OAuth
- Implementado en el mismo binario.
- Endpoints necesarios:
  - Metadatos del recurso protegido (`/.well-known/oauth-protected-resource`).
  - Metadatos del servidor de autorización (`/.well-known/oauth-authorization-server`).
  - Registro dinámico de clientes (DCR).
  - Autorización: **una única página HTML renderizada en el servidor**, con un campo de contraseña. No hace falta un frontend aparte.
  - Emisión y refresco de tokens.
- Un middleware valida el token de acceso en cada petición al endpoint MCP.
- Clientes, códigos de autorización y tokens se guardan en PostgreSQL para que sobrevivan a reinicios y redespliegues. Si se perdieran, habría que reconectar el conector en Claude.

**Requisitos para Claude:**
- **PKCE obligatorio con `S256`.** Se rechazan `plain` y las peticiones sin `code_challenge`.
- **401 con descubrimiento.** Toda petición al endpoint MCP sin un token válido responde `401` con la cabecera `WWW-Authenticate: Bearer resource_metadata="<PUBLIC_BASE_URL>/.well-known/oauth-protected-resource"`, para que Claude encuentre los metadatos.
- **Parámetro `resource` (RFC 8707).** Se valida contra `<PUBLIC_BASE_URL>/mcp` en la autorización y en la emisión del token. El token queda ligado a ese recurso y el middleware lo verifica.
- **Redirect URIs permitidas en el registro dinámico.** Solo se aceptan `https://claude.ai/api/mcp/auth_callback` y `https://claude.com/api/mcp/auth_callback`, más las que se indiquen en `OAUTH_EXTRA_REDIRECT_URIS` para pruebas locales. Cualquier otra se rechaza.
- **Tokens guardados como hash** (SHA-256), nunca en claro.
- **Vigencias:** el código de autorización es de un solo uso y caduca en unos 5 minutos. El access token dura poco (por ejemplo, 1 hora) y el refresh token se rota en cada uso.
- **Metadatos del servidor de autorización:** declaran `code_challenge_methods_supported: ["S256"]`, `grant_types_supported: ["authorization_code", "refresh_token"]` y `token_endpoint_auth_methods_supported: ["none"]`, porque Claude es un cliente público.

**Protección de la contraseña contra fuerza bruta:**

La contraseña de la página de autorización es la única barrera del flujo OAuth. Limitar las redirect URIs no basta. Un atacante puede probar contraseñas enviando el formulario directamente y, cuando acierte, agregar la URL del servidor como conector en su propia cuenta de Claude. Si lo consigue, el destinatario fijo limita el daño, pero aun así podría mandarte mensajes falsos o desvincular el bot con `whatsapp_logout`.

- **Contraseña larga y aleatoria** en `OAUTH_PASSWORD`, de al menos 32 caracteres generados (por ejemplo, `openssl rand -base64 24`). Solo se escribe una vez al conectar Claude.
- **Comparación en tiempo constante** con `crypto/subtle.ConstantTimeCompare`, para que el tiempo de respuesta no revele información.
- **Retraso tras cada intento fallido** de 1–2 segundos antes de responder.
- **Bloqueo temporal global:** tras 5 fallos seguidos, se rechazan los intentos durante 15 minutos. Es global, no por IP, porque por IP se esquiva usando muchas IPs. Como la autorización se hace muy pocas veces, no importa que un atacante pueda bloquear temporalmente al usuario legítimo. El contador vive en memoria; que se reinicie en cada redespliegue es aceptable.
- **Registro en los logs** de cada intento fallido y de cada bloqueo, sin incluir la contraseña probada.

### 4.3 Cliente whatsmeow
- Sesión guardada en PostgreSQL con el `sqlstore` de whatsmeow. El `*sql.DB` se abre con el adaptador `database/sql` de pgx (`github.com/jackc/pgx/v5/stdlib`) y se pasa a `sqlstore.NewWithDB(db, "postgres", log)`, con el dialecto `"postgres"` indicado explícitamente. pgx se registra como `"pgx"`, un nombre que whatsmeow no reconoce como dialecto. Whatsmeow crea y migra sus propias tablas. Al implementar, hay que confirmar la firma de `NewWithDB` en la versión de whatsmeow que se use.
- **Vinculación:** se hace una sola vez con código de emparejamiento, para el número de `WA_SENDER`. Hay dos formas de obtener el código:
  - **Desde el MCP**, con la herramienta `whatsapp_pair`: Claude muestra el código en la conversación. Es la forma principal.
  - **Desde los logs**, como respaldo.
  
  El código se introduce en el teléfono en *Dispositivos vinculados → Vincular un dispositivo → Vincular con número de teléfono*.
- **El servidor arranca aunque WhatsApp no esté vinculado.** Es necesario para que el MCP esté disponible y se pueda vincular desde Claude. Mientras tanto, los envíos responden con error y `/health/whatsapp` lo refleja.
- **Flujo interno de `whatsapp_pair`:** abrir la conexión, esperar a que esté lista para emparejar (primer evento de QR), pedir el código con `PairPhone`, devolverlo a Claude y seguir escuchando en segundo plano hasta que se confirme la vinculación o expire. Si ya hay una sesión activa, la herramienta no hace nada e informa que ya está vinculado.
- **Concurrencia en la vinculación:** `whatsapp_pair` no es instantánea y puede recibir llamadas repetidas, porque el usuario la pida otra vez o porque Claude reintente la herramienta. Un segundo `PairPhone` invalida el código anterior, y dos procesos escuchando sobre el mismo cliente dejan estados incoherentes. Para evitarlo, la vinculación se gestiona con una **máquina de estados protegida por un mutex**:
  - Estados: `sin vincular`, `vinculando` (código emitido, con su vencimiento y una función para cancelar la espera en segundo plano) y `vinculado`.
  - `whatsapp_pair` en `vinculado`: no hace nada e informa que ya está vinculado.
  - `whatsapp_pair` en `vinculando` con el código vigente: devuelve **el mismo código** y su tiempo restante, sin pedir uno nuevo.
  - `whatsapp_pair` en `vinculando` con el código vencido: cancela la espera anterior y empieza una vinculación nueva.
  - `whatsapp_logout` usa el mismo mutex. Si hay una vinculación en curso, primero la cancela limpiamente y después cierra la sesión.
  - Los eventos de whatsmeow (vinculación confirmada, logout, desconexión) también cambian el estado tomando el mutex.
- El código de emparejamiento **caduca en pocos minutos**. Si expira, se vuelve a llamar a `whatsapp_pair`.
- **Reconexión:** en los siguientes arranques se reconecta automáticamente con la sesión guardada.
- **Verificación del remitente:** la sesión guardada debe corresponder al número de `WA_SENDER`. Si no coincide, se bloquean los envíos y se informa en `whatsapp_status` y `/health/whatsapp`, sin detener el servidor, para que se pueda corregir con `whatsapp_logout` y `whatsapp_pair`.
- **Verificación del destinatario:** cada vez que la conexión queda lista, se comprueba con `IsOnWhatsApp` que `WA_RECIPIENT` tenga WhatsApp. No se hace al arrancar, porque el servidor puede no estar vinculado todavía. Si el número no tiene WhatsApp, se bloquean los envíos con un error explícito y se informa en `whatsapp_status` y `/health/whatsapp`.
- **Cierre de sesión:** escuchar el evento de logout para detectarlo, registrarlo y reflejarlo en `whatsapp_status` y `/health/whatsapp`.
- **Sin historial:** el historial de chats que el teléfono envía al vincular no se descarga (`ManualHistorySyncDownload`). El bot solo envía a un destinatario fijo y no necesita conversaciones, contactos ni claves de otros chats.
- **Limpieza al cerrar sesión:** al cerrar la sesión (con `whatsapp_logout`, desde el teléfono o por WhatsApp) y al arrancar sin sesión, se vacían todas las tablas de whatsmeow salvo `whatsmeow_version`. whatsmeow borra en cascada casi todo al cerrar sesión, pero deja las relaciones número↔LID y los tokens de privacidad, que son datos de otras personas. Las tablas de OAuth no se tocan, para que el conector de Claude siga autorizado y se pueda volver a vincular desde él.

### 4.4 Healthcheck
Hay dos endpoints, porque el servidor debe poder desplegarse sin WhatsApp vinculado. Si el healthcheck de Railway dependiera de WhatsApp, el primer despliegue (todavía sin vincular) y cualquier redespliegue con la sesión caída fallarían.

| Endpoint | Qué verifica | Respuesta | Uso |
|---|---|---|---|
| `/health` | Base de datos | 200 si la base responde, 503 si no. El cuerpo es un JSON que incluye el estado de WhatsApp como dato informativo, pero ese estado no afecta el código de respuesta. | Healthcheck de Railway |
| `/health/whatsapp` | WhatsApp vinculado, conectado, remitente correcto y destinatario válido | 200 si todo está bien, 503 si algo falla | Monitoreo externo (por ejemplo, UptimeRobot) |

### 4.5 Instancia única y apagado ordenado
- Solo puede haber **una instancia con la sesión de WhatsApp conectada**. Si dos instancias se conectan con la misma sesión, se desconectan mutuamente.
- **Advisory lock:** al arrancar, la instancia toma un advisory lock de PostgreSQL (`pg_advisory_lock`) en una conexión dedicada antes de conectar whatsmeow. Si otra instancia ya lo tiene, la nueva espera, pero sigue sirviendo HTTP y `/health` sin conectar WhatsApp. Así se evitan dos conexiones simultáneas aunque Railway llegue a solapar contenedores.
- **Apagado ordenado:** al recibir `SIGTERM`, el orden es: dejar de aceptar peticiones HTTP, desconectar whatsmeow (`client.Disconnect()`), liberar el lock y cerrar la base de datos.

## 5. Variables de entorno

Nombres propuestos:

| Variable | Descripción | Origen |
|---|---|---|
| `PORT` | Puerto de escucha del servidor | Inyectada por Railway |
| `DATABASE_URL` | Cadena de conexión a PostgreSQL | Inyectada por Railway al vincular Postgres |
| `WA_SENDER` | Número del bot (remitente), con código de país y sin `+` | Manual |
| `WA_RECIPIENT` | Número del usuario (destinatario), con código de país y sin `+` | Manual |
| `OAUTH_PASSWORD` | Contraseña de la página de autorización OAuth. Aleatoria, de al menos 32 caracteres. | Manual (secreto) |
| `PUBLIC_BASE_URL` | URL pública del servicio, usada en los metadatos de OAuth | Manual |
| `WA_MAX_MESSAGE_LENGTH` | Largo máximo del texto de un mensaje (opcional, por defecto 4096) | Manual |
| `OAUTH_EXTRA_REDIRECT_URIS` | Redirect URIs adicionales permitidas en el registro dinámico, separadas por comas (opcional). Solo para pruebas locales, por ejemplo con MCP Inspector. **Vacía en producción.** | Manual |

Ningún secreto se guarda en el código ni en el repositorio.

## 6. Despliegue en Railway

- Servicio del backend en Go más un servicio de PostgreSQL en el mismo proyecto.
- HTTPS en el puerto 443 con la URL pública de Railway. Claude no acepta URLs con puertos distintos.
- La aplicación escucha en el puerto indicado por `PORT`.
- **Desactivar "App Sleeping" (modo serverless).** whatsmeow mantiene un websocket abierto con WhatsApp; si el servicio se duerme, la sesión se cae y los mensajes no salen.
- Healthcheck apuntando a `/health`, que solo depende de la base de datos.
- **Réplicas: 1.** Nunca escalar horizontalmente este servicio.
- **Desactivar el solapamiento de despliegues** (`RAILWAY_DEPLOYMENT_OVERLAP_SECONDS=0`) y dejar un tiempo de drenaje (`RAILWAY_DEPLOYMENT_DRAINING_SECONDS`) suficiente para el apagado ordenado. El advisory lock protege igual si esta configuración falla.
- No se necesitan volúmenes: todo el estado vive en PostgreSQL (en la fase 1; la fase 2 añade uno, ver §11.7).
- **`railway.json` caduca.** Railway marcó «Config as Code» como obsoleto: los archivos existentes funcionan hasta el 1 de enero de 2027. Después, los ajustes de esta sección (healthcheck, réplicas, sleep, solapamiento, drenaje, política de reinicio) hay que configurarlos en el panel del servicio o con variables de entorno. El README los lista uno por uno.

## 7. Configuración en Claude

1. Agregar un **conector personalizado** con la URL `https://<dominio-railway>/mcp`.
2. Completar el flujo OAuth una sola vez, en la página de contraseña del backend.
3. Pedirle a Claude que vincule WhatsApp (`whatsapp_pair`) y escribir el código en el teléfono del bot.
4. Usar el conector desde una conversación ("mándame un WhatsApp con…").
5. Para alertas automáticas, crear una **tarea programada** (por ejemplo, la revisión diaria de Gmail) que use el conector cuando encuentre algo importante.

## 8. Riesgos y mitigaciones

| Riesgo | Mitigación |
|---|---|
| **Baneo del número.** whatsmeow no es oficial; el riesgo existe igual con cualquier librería no oficial, incluidas las de Node. | Usar un **número secundario dedicado**, nunca el personal. Uso de bajo volumen y a un solo destinatario que tiene guardado el número. |
| **Desvinculación** si el teléfono principal del bot pasa unas dos semanas sin conectarse. | Abrir WhatsApp en ese teléfono periódicamente. Detectar el logout y reflejarlo en `/health/whatsapp`. Re-vincular desde Claude con `whatsapp_pair`. |
| **Vinculación no autorizada** a través del MCP. | Las herramientas de vinculación están detrás de OAuth. El código solo sirve para el número de `WA_SENDER`, exige tener ese teléfono en la mano y caduca en minutos. |
| **Pérdida de la sesión** en un redespliegue. | Sesión persistida en PostgreSQL. |
| **Dos instancias con la misma sesión** durante un redespliegue. | Advisory lock de PostgreSQL, solapamiento de despliegues desactivado, una sola réplica y apagado ordenado. |
| **Acceso no autorizado** al endpoint MCP. | OAuth obligatorio y destinatario fijo: aun en el peor caso, solo se podría escribir al propio usuario. |
| **Fuerza bruta** contra la contraseña de OAuth. | Contraseña aleatoria larga, comparación en tiempo constante, retraso tras cada fallo, bloqueo global tras 5 fallos y registro de los intentos. |
| **Vinculaciones simultáneas** que invalidan el código o dejan estados incoherentes. | Máquina de estados con mutex: una llamada repetida devuelve el mismo código vigente, y logout cancela la vinculación en curso. |
| **Cambios del protocolo de WhatsApp** que rompan la librería. | Mantener whatsmeow actualizado; su mantenedor lo usa en producción y suele corregir rápido. |
| **Envíos en bucle** desde Claude o una tarea programada. | Sin rate limit por ahora; queda como mejora futura. |

## 9. Fuera de alcance (por ahora)

- Rate limit general de las herramientas MCP. El bloqueo por intentos fallidos de la página de autorización sí está incluido; ver §4.2.
- Envío de imágenes, documentos u otros archivos.
- Recepción y respuesta de mensajes entrantes: se aborda en la fase 2 (§11), como modo opcional.
- Página de administración para re-vincular WhatsApp desde el navegador (cubierto por las herramientas MCP de vinculación).

## 10. Próximos pasos

1. ~~Conseguir el número secundario para el bot.~~ Hay un número de prueba; falta el definitivo para producción.
2. ~~Definir la estructura del proyecto y los paquetes.~~ Hecho.
3. ~~Implementar los componentes (configuración, base de datos, WhatsApp, OAuth, MCP, health).~~ Hecho y probado en local con el número de prueba: vinculación, envío, reinicio, logout con limpieza y dos instancias.
4. Desplegar en Railway.
5. Agregar el conector en Claude, vincular WhatsApp desde el MCP y hacer pruebas.
6. Configurar la tarea programada de alertas.
7. Diseñar e implementar la fase 2 (§11).

## 11. Fase 2: chatbot con Claude Code (opcional)

### 11.1 Objetivo

Que el usuario pueda **escribirle al bot por WhatsApp y recibir respuesta de Claude**, con acceso a sus conectores de claude.ai (Gmail, Notion, Google Calendar, Google Drive…). Es un **modo opcional**: quien despliegue el repositorio solo para enviar mensajes sigue usando la versión ligera, sin descargar nada adicional.

### 11.2 Decisiones

| Tema | Decisión | Motivo |
|---|---|---|
| Motor | **Claude Code sin interfaz** (`claude -p`) dentro del contenedor | Funciona con la suscripción de claude.ai. Es oficial y tiene acceso a los conectores. |
| API de Claude | No se usa | Se paga por uso, aparte de la suscripción, y no tiene acceso a los conectores de claude.ai. |
| Automatizar claude.ai o Claude Desktop con un navegador | Descartado | Va contra los términos de uso (acceso automatizado) y arriesga la suspensión de la cuenta. Además es frágil, y Claude Desktop no existe para Linux. |
| Autenticación de Claude Code | **Inicio de sesión con la cuenta de claude.ai**, no `claude setup-token` | La documentación de Claude Code indica que el token de `setup-token` *«can't […] fetch claude.ai connectors»*. Los conectores solo se cargan con el inicio de sesión de la suscripción. |
| Inicio de sesión en el servidor | **Desde el MCP** (y renovación por WhatsApp) | Mismo patrón que `whatsapp_pair`: el servidor lanza el inicio de sesión, devuelve el enlace y recibe el código. |
| Activación | **Una variable, `BOT_ENABLED`**, leída al construir y al ejecutar | Cambiar la variable y redesplegar basta para pasar de un modo a otro. |
| Remitente aceptado | **Solo `WA_RECIPIENT`** | El bot responde únicamente al usuario. Ignora grupos, otros chats y los mensajes propios. |

### 11.3 Validación realizada (prueba local en Docker, 8 de diciembre de 2026)

Se validó con un contenedor aislado (Node 22 + Claude Code 2.1.337) y un volumen para la configuración:

| Punto | Resultado |
|---|---|
| `claude auth login` lanzado desde un programa, **sin terminal** | ✅ Imprime el enlace y espera el código por la entrada estándar («Paste code here if prompted >»). No hace falta una pseudo-terminal. |
| Enviar el código desde fuera (por una tubería) | ✅ «Login successful» |
| Estado consultable | ✅ `claude auth status --json` devuelve `loggedIn`, `authMethod` (`claude.ai`), `subscriptionType` y `loginExpiresAt` |
| Conectores en el contenedor | ✅ `claude mcp list`: Notion, Gmail, Google Calendar y Google Drive conectados |
| `claude -p` usando conectores | ✅ Llamó a Notion y Gmail (solo lectura) y respondió bien en ~5 s |
| Persistencia | ✅ La sesión sobrevivió a recrear el contenedor con el mismo volumen |
| Vigencia de la sesión | ~4 semanas (`loginExpiresAt`) |
| Carga de conectores tras arrancar | Se cargan en segundo plano: en un arranque Notion tardó unos segundos en aparecer |

El contenedor, el volumen y la imagen de prueba se eliminaron después de cerrar la sesión.

### 11.4 Arquitectura

```
WhatsApp del usuario
      │ mensaje
      ▼
whatsmeow (conexión existente)
      │ filtro: chat 1:1, remitente = WA_RECIPIENT (número o LID), solo texto
      ▼
Cola secuencial (un mensaje a la vez)
      │ marca como leído y muestra "escribiendo…"
      ▼
claude -p "<mensaje>" --resume <conversación> --output-format json
         --append-system-prompt <instrucciones> --allowedTools <lista>
      │ (sesión de claude.ai en el volumen → conectores disponibles)
      ▼
Respuesta → WhatsApp (dividida si supera el máximo)
```

### 11.5 Componentes

**Mensajes entrantes**
- Se procesa `events.Message` de whatsmeow solo si:
  - es un chat individual (no grupo, ni estado, ni canal);
  - no es un mensaje propio;
  - el remitente es `WA_RECIPIENT`, comparando por número y por LID (WhatsApp puede identificar al remitente por cualquiera de los dos);
  - y es texto (`conversation` o `extendedTextMessage`).
- Todo lo demás se ignora sin guardarse. A un mensaje del destinatario que no sea texto (audio, imagen) se le responde que por ahora solo se admite texto.
- Cola secuencial con límite de tamaño. Los mensajes que llegan mientras Claude responde esperan su turno.
- Comando `/nuevo`: empieza una conversación limpia (descarta el `session_id` guardado).

**Invocación de Claude Code**
- Se ejecuta `claude -p` como proceso hijo, con tiempo máximo por respuesta (por ejemplo, 3 minutos).
- `--output-format json`: de la salida se toman `result`, `session_id`, `is_error` y `permission_denials`.
- `--resume <session_id>` mantiene el hilo. En PostgreSQL se guarda solo el `session_id` de la conversación activa; el historial lo gestiona Claude Code en su carpeta del volumen.
- `--append-system-prompt`: instrucciones del bot. Responder breve y en formato apto para WhatsApp, usar el idioma del usuario y no ejecutar acciones de escritura sin confirmación.
- `--allowedTools`: lista blanca configurable (§11.6).
- Respuestas de más de `WA_MAX_MESSAGE_LENGTH` caracteres se dividen en varios mensajes.
- Mientras Claude trabaja, se envía el estado «escribiendo…» (`SendChatPresence`).

**Inicio de sesión de Claude Code**

| Herramienta MCP | Función |
|---|---|
| `claude_login_start` | Lanza `claude auth login --claudeai` en segundo plano y devuelve el enlace de autorización. Si ya hay un inicio de sesión en curso, devuelve el mismo enlace. |
| `claude_login_finish` | Recibe el código que muestra claude.ai tras autorizar y se lo pasa al proceso que espera. Confirma con `claude auth status`. |
| `claude_status` | Indica si hay sesión, con qué tipo de suscripción, cuándo caduca y si los conectores cargaron. |
| `claude_logout` | Cierra la sesión de Claude Code en el servidor (`claude auth logout`). |

- Máquina de estados con mutex, como en la vinculación de WhatsApp: sin sesión, iniciando y con sesión. El proceso de inicio de sesión se cancela si no se completa en unos minutos.
- **Renovación por WhatsApp:** unos días antes de `loginExpiresAt`, el bot avisa al usuario y le manda el enlace; el usuario responde con el código. Si la sesión ya caducó, el bot responde a cualquier mensaje con el enlace de inicio de sesión en lugar de fallar en silencio.
- `/health` añade el estado de la sesión de Claude Code como dato informativo, sin afectar al código de respuesta. `/health/bot` responde 503 si el bot está activado pero sin sesión.

**Conectores tras el arranque**
- Claude Code carga los conectores en segundo plano. Antes de atender el primer mensaje tras arrancar, el servidor espera a que `claude mcp list` los muestre, con un tiempo máximo. Si un conector no aparece, la respuesta lo indica.

### 11.6 Seguridad

- **El servidor guarda una sesión de la cuenta de claude.ai** con acceso a los conectores (correo, Notion, etc.). El volumen y el servicio deben protegerse como un equipo desbloqueado del usuario. `claude_logout` y la desvinculación desde claude.ai permiten revocarla.
- **Herramientas en lista blanca** (`BOT_ALLOWED_TOOLS`):
  - Por defecto, solo herramientas de lectura de los conectores (buscar y leer correos, buscar y leer páginas de Notion, ver el calendario).
  - Las de escritura (enviar o borrar correos, editar Notion) se habilitan explícitamente. Aun así, deben pedir confirmación al usuario por WhatsApp antes de ejecutarse.
  - **Nunca** se habilitan `Bash`, `Write`, `Edit` ni herramientas que toquen el sistema de archivos del servidor.
- **Inyección de instrucciones (prompt injection):** un correo, una página o un texto reenviado puede contener instrucciones dirigidas a Claude. Las instrucciones del bot indican tratar ese contenido como datos, y la lista blanca limita el daño posible.
- **Límites:** máximo de mensajes por hora, tamaño máximo de la cola y tiempo máximo por respuesta, para evitar bucles y consumo excesivo del plan.
- **Herramientas de login protegidas por el OAuth existente.** Además, completar el inicio de sesión exige autorizar con la cuenta de claude.ai, y el código es de un solo uso.

### 11.7 Despliegue

**Un solo Dockerfile, elegido por `BOT_ENABLED`:**

```dockerfile
ARG BOT_ENABLED=false
FROM golang:1.26 AS build
# … compila el binario …

FROM gcr.io/distroless/static-debian12:nonroot AS runtime-false   # ~40 MB
COPY --from=build /out/server /server
ENTRYPOINT ["/server"]

FROM node:22-bookworm-slim AS runtime-true                         # ~300 MB
RUN npm install -g @anthropic-ai/claude-code
COPY --from=build /out/server /server
ENTRYPOINT ["/server"]

FROM runtime-${BOT_ENABLED}
```

- **En la construcción:** Railway pone las variables del servicio a disposición de la construcción si el Dockerfile las declara con `ARG`. Con `BOT_ENABLED=false` no se descargan Node.js ni Claude Code.
- **En la ejecución:** el servidor lee `BOT_ENABLED`. Si vale `true` pero falta Claude Code en la imagen, registra un error claro («redespliega para reconstruir la imagen») y sigue en modo solo envío, sin caerse.
- **Volumen** (solo en modo bot):
  - Se monta en `/data` y se usa `CLAUDE_CONFIG_DIR=/data/claude`, para que la sesión y el historial de Claude Code sobrevivan a los redespliegues.
  - Railway monta los volúmenes como `root` y al arrancar, no durante la construcción. Por eso la imagen del bot corre como root, o se define `RAILWAY_RUN_UID=0`.
- **Acceso de emergencia:** `railway ssh` abre una terminal en el contenedor (requiere registrar una clave SSH), por si hubiera que iniciar sesión o diagnosticar a mano.
- **Desarrollo local:** `docker build .` genera la imagen ligera y `docker build --build-arg BOT_ENABLED=true .` la del bot.

### 11.8 Nuevas variables de entorno (solo modo bot)

| Variable | Descripción | Por defecto |
|---|---|---|
| `BOT_ENABLED` | Activa el modo bot, en la construcción y en la ejecución | `false` |
| `CLAUDE_CONFIG_DIR` | Carpeta de configuración y sesión de Claude Code (en el volumen) | `/data/claude` |
| `BOT_ALLOWED_TOOLS` | Lista blanca de herramientas que puede usar Claude | Solo lectura de conectores |
| `BOT_SYSTEM_PROMPT` | Instrucciones adicionales para el bot | Instrucciones base |
| `BOT_MAX_MESSAGES_PER_HOUR` | Límite de mensajes atendidos por hora | `30` |
| `BOT_RESPONSE_TIMEOUT` | Tiempo máximo por respuesta | `3m` |
| `BOT_LOGIN_RENEW_DAYS` | Días de antelación para avisar de la caducidad de la sesión | `3` |

### 11.9 Riesgos y pendientes

| Riesgo o pendiente | Mitigación o acción |
|---|---|
| **Términos de uso.** La documentación revisada no confirma si una suscripción Pro o Max puede usarse para un bot siempre encendido. | Revisar los términos vigentes antes de activarlo. Uso estrictamente personal. |
| **Límites del plan.** El bot consume los mismos límites de uso que claude.ai. | Límite de mensajes por hora. Avisar al usuario si Claude Code informa que se alcanzó el límite. |
| **Caducidad de la sesión** (~4 semanas). | Aviso previo y renovación por WhatsApp o MCP. |
| **Cambios en la CLI de Claude Code** (formato de salida, textos del inicio de sesión). | Fijar la versión de Claude Code en la imagen y actualizarla a propósito. Detectar el enlace con una expresión regular y comprobar el resultado con `claude auth status --json`, no con textos. |
| **Inyección de instrucciones.** | Lista blanca de herramientas, confirmación para escrituras e instrucciones del bot (§11.6). |
| **Imagen más pesada y respuesta más lenta** (~5 s o más por mensaje). | Aceptado: es el precio del modo bot, y el modo solo envío no se ve afectado. |
| **Pendiente:** Railway no documenta si un `ARG` declarado antes del primer `FROM` (el usado en `FROM runtime-${BOT_ENABLED}`) recibe la variable del servicio. | Probarlo en el primer despliegue del modo bot. Si no funciona, hay dos alternativas documentadas: `RAILWAY_DOCKERFILE_PATH=Dockerfile.bot`, o declarar el `ARG` dentro de una etapa e instalar Claude Code con un `RUN` condicional (la imagen ligera crecería un poco). |
| **Pendiente:** Railway no documenta si al cambiar una variable el redespliegue reconstruye la imagen o reutiliza la anterior. | La comprobación al arrancar detecta el desajuste y lo informa. Si ocurre, forzar una reconstrucción desde el panel. Por la semántica de Docker, un `ARG` con otro valor invalida la caché de las capas que dependen de él. |
| **Pendiente:** Railway no documenta si usa BuildKit, que es lo que permite saltarse las etapas que no se usan. | Indicio a favor: admite `RUN --mount=type=cache`, propio de BuildKit. Verificarlo en el primer despliegue mirando qué etapas se construyen. |

### 11.10 Fuera de alcance de la fase 2

- Audios, imágenes y documentos entrantes (más adelante: Claude puede leer imágenes; los audios requieren transcripción).
- Varios usuarios o grupos.
- Respuestas en paralelo (se atiende un mensaje a la vez).

### 11.11 Pasos

1. Revisar los términos de uso de la suscripción para este uso.
2. Dockerfile con `BOT_ENABLED` y probarlo en Railway (los tres pendientes de §11.9).
3. Inicio de sesión de Claude Code por MCP (`claude_login_*`) y estado en `/health`.
4. Recepción de mensajes con filtro de remitente, cola y límites.
5. Invocación de `claude -p` con lista blanca, instrucciones y continuidad de la conversación.
6. Renovación de la sesión por WhatsApp.
7. Pruebas en local con Docker y después en Railway.