# Proxy LLMs — Go port

Migración del proxy TypeScript (`src/`) a Go. El servidor usa solo biblioteca
estándar; la TUI de dos paneles usa Bubble Tea / Bubbles / Lip Gloss. El código
TypeScript original se conserva intacto.

## Resiliencia y funciones NVIDIA

- Los streams SSE se registran como incompletos si terminan sin `[DONE]`. Si
  upstream se corta o supera el timeout de inactividad después de empezar a
  transmitir, el cliente recibe un evento SSE de error cuando la conexión aún
  permite escribirlo y las métricas guardan el tipo de fallo. El proxy no
  reintenta una respuesta parcial, porque eso duplicaría texto o tool calls.
- `POST /v1/embeddings` acepta el formato OpenAI y agrupa solicitudes
  concurrentes compatibles durante 8 ms (máximo 64 entradas por llamada). Se
  agrupan solo las que comparten proveedor, modelo y opciones; cada respuesta
  recibe únicamente sus vectores y sus índices vuelven a empezar en cero.
- `GET /v1/models` agrega el catálogo de NVIDIA NIM consultado en `/models`,
  con caché de 5 minutos y fallback a los modelos configurados cuando NIM no
  responde. Los IDs dinámicos pueden usarse como `nvidia/<id-del-catálogo>`.
- En modelos DeepSeek de NVIDIA se acepta `reasoning_effort` y el campo
  `thinking` booleano o `{ "type": "enabled" | "disabled" }`; se traduce a
  `chat_template_kwargs.thinking` para NIM.
- `mistralai/mistral-large-4-1t-a52b` usa `reasoning_effort: "high"` (es el
  único interruptor que honra; `chat_template_kwargs.enable_thinking` se
  ignora), `temperature: 0` y `top_p: 1` para respuestas deterministas de
  código, con `max_tokens: 16384` porque el presupuesto incluye el razonamiento.

## Ejecutar

```bash
cd go
go run ./cmd/proxy           # servidor + TUI en vivo (:8787 o $PORT)
go run ./cmd/proxy --notui   # solo servidor (modo servicio)
go test ./...               # tests unitarios
go vet ./...
```

Por defecto el arranque muestra el TUI en la misma consola mientras el proxy
atiende peticiones. `--notui` lo desactiva para systemd/Docker.

`scripts/run.sh` comprueba antes de lanzar si ya hay un `proxy-llms` en marcha:
DuckDB solo admite un proceso por archivo, así que imprime el PID y el comando
para matar y sale con error en vez de dejar que el arranque muera por un lock.
Define `SKIP_RUNNING_CHECK=1` si necesitas dos instancias con distinto
`DUCKDB_PATH` y `PORT`. Los fallos de arranque se muestran en la terminal como
`[ERROR] FATAL: <motivo>` (y también en el log en disco); los panics del
goroutine principal añaden el stack.

### Build con variables embebidas y lanzamiento

```bash
# Build recomendado: sin secretos dentro del binario.
./scripts/build.sh

# Build con configuración embebida (solo si lo necesitas).
# ENV_FILE por defecto: .env de la raíz del repo (el de wrangler) y, si no
# existe, go/.env. En runtime, el entorno siempre gana sobre lo embebido:
EMBED_ENV=1 ./scripts/build.sh
EMBED_ENV=1 ENV_FILE=/otra/ruta.env ./scripts/build.sh

# Lanza bin/proxy-llms con TUI (usa --config / entorno / valores embebidos).
./scripts/run.sh                                      # servidor + TUI
./scripts/run.sh --notui                              # solo servidor
CONFIG_FILE=./config.env ./scripts/run.sh             # archivo de configuración
BIN=/ruta/al/binario ./scripts/run.sh                 # binario alternativo
```

Salida: `bin/proxy-llms` (un único binario, con modo TUI incluido). Para
comprobar qué claves quedaron embebidas, sin mostrar valores:
`bin/proxy-llms embedded`.

Los rechazos de autenticación (`401` del proxy y `403` de `/metrics`) se registran
como `[auth] Unauthorized` / `[metrics] Unauthorized` con método, ruta e IP del
cliente. Como el primer segmento de la ruta **es** el token, se redacta (`/***/v1/...`);
el token o el valor de `X-Metrics-Token` **nunca** se escriben en el log. Con el
TUI activo, la línea aparece en el panel de logs.

> Aviso: embeber credenciales en un binario no es seguro (cualquiera con el
> ejecutable puede extraerlas). Úsalo solo en entornos controlados; en
> producción inyecta los secretos en tiempo de ejecución mediante tu gestor
> de secretos. El script no commitea ni imprime `.env`.

### Archivo de configuración (recomendado en vez de embeber secretos)

Se incluye `go/config.env` con todos los ajustes por defecto y las claves
sensibles como referencias `${VAR}` (sin secretos literales, se puede
commitear). El binario lo carga automáticamente si está en el directorio de
trabajo o junto al ejecutable; `PROXY_CONFIG_FILE` o `--config` permiten
indicar otra ruta. `proxy.env` sigue aceptándose como nombre alternativo por
compatibilidad.

Formato `KEY=VALUE`, con comentarios `#`, prefijo `export` opcional y
referencias `${VAR}` resueltas en tiempo de arranque:

```dotenv
# config.env (sin secretos literales)
PORT=8787
DEBUG=false
NIM_MAX_CONTEXT_TOKENS=200000
NVIDIA_API_KEY=${NVIDIA_API_KEY}
GINAPSE_TOKEN=${GINAPSE_TOKEN}
```

```bash
# Tres formas equivalentes de indicar el archivo:
./scripts/run.sh --config ./config.env
CONFIG_FILE=./config.env ./scripts/run.sh
PROXY_CONFIG_FILE=./config.env ./bin/proxy-llms

# Overrides puntuales (máxima prioridad):
./scripts/run.sh --config ./config.env --set PORT=8790 --set DEBUG=true
```

Precedencia: **CLI `--set` > entorno > archivo > `.env` local > valores
embebidos**. Todas las variables presentes en el entorno del proceso son
resolubles (no solo una lista fija), igual que hace `wrangler dev`. Las
referencias `${VAR}` se resuelven con esa misma precedencia; el `.env` local se
busca en el directorio de trabajo, junto al ejecutable o hasta dos niveles
superiores (para `go/bin/`). Por eso `PROXY_API_KEY=${PROXY_API_KEY}` toma el
mismo valor que usaba el Worker. `DOTENV_FILE` permite indicar otra ruta.
Una auto-referencia del archivo (`KEY=${KEY}`) no se bloquea a sí misma: pasa
al siguiente origen. Los valores nunca se escriben en el log. Si el archivo
tiene permisos
distintos de `0600`, el proxy emite una advertencia.

La implementación Go guarda métricas y eventos del rate limiter en DuckDB,
por defecto en el archivo `data/proxy-llms.duckdb` (`DUCKDB_PATH`). Al reiniciar
restaura el historial de métricas reciente, los slots aún dentro de su ventana
de 60 s (incluidos los programados en el futuro por `NIM_SLOT_DELAY_MS`, de modo
que el espaciado sobrevive al reinicio), los despachos reales a NVIDIA y
cualquier circuito abierto que siga vigente. Cuando un circuito vence por tiempo
se escribe también un `circuit_close`, para que un reinicio no herede una
penalización que ya terminó. Si un cliente cancela mientras su request espera el
slot programado, se liberan el lease y los slots y se escribe un `slot_refund`
para que el reinicio no vuelva a cobrar esa request cancelada. Los leases de
concurrencia no se restauran porque las peticiones en curso no pueden
reanudarse después de un crash. Mantén `DUCKDB_PATH` en almacenamiento
persistente si ejecutas el proxy en un contenedor.

También persiste hasta 1000 trazas recientes de prompts. Cada una enlaza su ID
con los intentos upstream y sus status, los `tool_call` generados y los
`tool_result` recibidos, además del coste por tipo de slot. Cuando un
`tool_result` coincide con un `tool_call` anterior, la traza muestra el prompt
de origen. No se guardan prompts, argumentos de herramientas, contenido de
resultados ni claves. En el TUI pulsa `t` para alternar el panel derecho entre
SLOTS y el árbol TRAZAS; los IDs de prompt coinciden con las líneas `[trace]`,
`[ratelimit] dispatch` y `[metrics]` del log.

El backend anterior usaba chDB y guardaba sus datos bajo `data/chdb`. Esos
archivos se conservan al migrar, pero no se pueden abrir directamente con
DuckDB; `CHDB_PATH` está obsoleto: si está definida solo genera un aviso.
Para compilar el binario con DuckDB se necesita CGO y un compilador C (`gcc` en Linux).

Con esto, el binario puede distribuirse **sin secretos**: el archivo solo
contiene ajustes y referencias, y los valores sensibles los inyecta el gestor
de secretos en el entorno del proceso.

## Equivalencias de arquitectura

| TypeScript / Cloudflare Workers | Go |
|---|---|
| Hono (`server.ts`, `routes/`) | `net/http.ServeMux` en `internal/controllers/app.go` |
| Middleware CORS / `proxy-auth.ts` | `internal/middleware` |
| `controllers/` | `internal/controllers` (misma responsabilidad:request → provider → respuesta) |
| `providers/` | `internal/providers` (NVIDIA, OpenRouter, LMStudio, LlamaCPP, Ollama) |
| `config/providers.ts` | `internal/config` (alias, defaults y resolución de modelos) |
| `transformers/` | `internal/transformers` (OpenAI ↔ Claude, SSE → Claude SSE) |
| `parsers/` y `transformers/rtk/` | `internal/parsers` y `internal/rtk` |
| Durable Object `RateLimiter` | `internal/ratelimit` (mutex + ventana deslizante en memoria) |
| Durable Object `Processor` | `internal/processor` (goroutines + canales + WebSocket) |
| Analytics Engine | `internal/metrics.Store` (agregaciones en memoria, mismos campos JSON) |
| `AnalyticsEngine.writeDataPoint` | `internal/metrics.Collector` (TTFT, tokens/s, SSE) |
| `crypto.randomUUID().slice(0,8)` | `controllers.requestID()` |

## Variables de entorno

Las mismas que el Worker (`NVIDIA_API_KEY`, `NVIDIA_BASE_URL`, `ANTHROPIC_*`,
`PROXY_API_KEY`, `METRICS_TOKEN`, `DEBUG`, `LOG_PAYLOAD`, `LOG_METRICS`,
`RTK_ENABLED`, `CAVEMAN_*`, `PORT`, `LOG_DIR`, `LOG_MAX_BYTES`,
`LOG_MAX_BACKUPS`). No se leen `.env`; inyéctalas con tu
gestor de secretos habitual.

## Logs

Formato: `[2026-11-30T20:47:15.686Z] [NIVEL] mensaje` (UTC, milisegundos).

| Nivel | Visibilidad |
|---|---|
| `DEBUG` | solo con `DEBUG=true` |
| `INFO` | con `DEBUG=true`, o siempre en el historial del TUI (ver nota) |
| `WARN`, `NOTICE`, `ERROR` | siempre |

> Nota: mientras el TUI está activo registra también las líneas `INFO`
> (`[access]`, `[metrics]`) en su panel de logs aunque `DEBUG` esté en
> `false` (`logger.SetHistoryInfo(true)`); la salida de texto plano (stderr)
> sigue cerrada sin `DEBUG=true`. Al salir del TUI o en modo `--notui` el
> comportamiento vuelve a ser el de la tabla.

### Log rotacional a disco

Todas las líneas (todos los niveles, con o sin `DEBUG`) se copian de forma
durable a `<LOG_DIR>/proxy-llms.log`, rotado al superar `LOG_MAX_BYTES` bytes
guardando hasta `LOG_MAX_BACKUPS` backups con timestamp
(`proxy-llms-2026-12-01T17-57-42.270Z.log`). Es independiente del TUI: si el
proceso crashea y el TUI desaparece, las pistas quedan en disco. Un pánico
dentro del TUI se registra con stack en el log de disco (`TUI panic: ...`) y
el proceso cae a modo headless en vez de morir en silencio.

| Variable | Default | Descripción |
|---|---|---|
| `LOG_DIR` | `logs` | directorio del log rotacional; `off`/`none`/`false` lo desactiva |
| `LOG_MAX_BYTES` | `10485760` (10 MiB) | tamaño máximo antes de rotar |
| `LOG_MAX_BACKUPS` | `5` | backups con timestamp que se conservan |

Además, al arrancar se captura el **fd 2** dentro del log rotacional
(`logger.CaptureStderr`): los *fatal errors* del runtime y los panics no
recuperados de cualquier goroutine los escribe el runtime a fd 2, así que el
stack del crash queda garantizado en `<LOG_DIR>/proxy-llms.log` (la rotación
re-apunta fd 2 al archivo nuevo). El sink normal del logger se conserva en el
fd 2 original, así que la salida por terminal no se duplica. Verificado con
`kill -QUIT`: el volcado de goroutines aparece en el log de disco.

El access log excluye `GET /debug/slots` (el TUI lo sondea cada 2 s; no debe
ensuciar ni el panel ni el archivo).

- **Access log**: una línea por petición — `[access] GET /***/v1/models -> 200 (154B) in 3ms from 127.0.0.1:...`.
  El primer segmento de la ruta se redacta salvo en rutas públicas (`/health`,
  `/metrics`, `/api/...`, `/debug/...`, `/stop`, `/v1/...`). 5xx → `ERROR`,
  429 → `WARN`, resto → `INFO`.
- **Auth**: `401` → `[auth] Unauthorized: GET /***/v1/models from <ip>`; `403`
  de `/metrics` → `[metrics] Unauthorized: ...`. El token nunca se registra.
- **Rate limit** (origen explícito en el texto y en el color del TUI):
  - denegación **local** (nada se envía a NVIDIA) → `[ratelimit] LOCAL DENIAL provider=nvidia reason=circuit_open retryAfterMs=... limit=32 — no request sent to NVIDIA API`; el access log añade `[LOCAL 429 reason=... — no request sent to NVIDIA API]`, el error usa el código `local_rate_limited` y la métrica `err=LOCAL_DENIAL(no request sent to NVIDIA API)`. Color **naranja claro** (`216`) en el panel de logs.
  - bloqueo de la **API de NVIDIA** (429 real) → `[ratelimit] NVIDIA API 429 — circuit OPEN provider=nvidia ttlMs=2400000 until=... (no more requests to NVIDIA until then)`; el access log añade `[NVIDIA API 429 — denied by NVIDIA API]`, el código es `upstream_rate_limited` y la métrica `err=NVIDIA_API_429(denied by NVIDIA API)`. Color **rojo claro** (`210`).
  - Los archivos de log llevan el texto (sin códigos ANSI); el color se aplica al renderizar el TUI.
- **Streams**: inicio/fin en `DEBUG` (`[stream] start/end requestId=...`);
  stream inactivo abortado → `WARN` + evento `stream_idle_timeout`. Si NIM
  devuelve `200` pero cierra sin producir ni un delta de contenido (`chunks=0`,
  típico tras ~5 min), el proxy **reintenta una vez** antes de escribir el
  evento de error al cliente: `WARN [stream] id=... empty upstream stream (no
  content), retrying once`. El cliente ve un único stream continuo.
- **Métricas por request** (INFO, visible con `DEBUG=true` y siempre en el
  panel de logs del TUI), una línea comparable con el bloque `[METRICS]` de la
  versión TS, ampliada con diagnóstico de streams:
  `[metrics] id=... model=... provider=... status=200 stream=true max_tokens=32768 ttft=434ms gen=2214ms total=2650ms prompt=0 completion=93 tok/s=42.01 finish=length chunks=33 chars=373 first_content=500ms gap=120ms upstream=2214ms retries=0 eof=done upstream_id=<X-Request-Id>`.
  Todos esos campos se persisten en DuckDB (`stream_chunks`, `stream_chars`,
  `stream_retries`, `first_content_ms`, `max_gap_ms`, `upstream_ms`, `eof_kind`,
  `upstream_request_id`); las bases antiguas se migran automáticamente al
  abrir, sin pérdida de filas. `first_content_ms` mide hasta el primer delta
  con contenido (no hasta el primer `data:`), y `max_gap_ms` la pausa mayor
  entre deltas: sirven para distinguir un modelo lento de un stream vacío.
  En streams, los hitos van en `DEBUG` como en la versión TS:
  `[stream] first SSE data chunk received (requestId=...)`,
  `[stream] finish_reason=tool_calls (requestId=...)`,
  `[stream] [DONE] received (requestId=...)`.
  Si un stream termina sin `finish_reason` se añade
  `WARN [stream] id=... ended without finish_reason (error=<tipo>)`, incluso
  cuando ya traía un error (`incomplete_stream`, `local_rate_limited`).
  El último request también sale en `GET /debug/slots` (campo `lastRequest`)
  y en el panel derecho del TUI como línea `último: ...`.
- **Pánico**: `Application Error: ... | MÉTODO /ruta/redactada from <ip>` + stack trace.
- **Contexto**: rechazar una petición por `NIM_MAX_CONTEXT_TOKENS` deja un
  `WARN [context] request rejected: ...` y responde `400`. El contexto se mide
  en tokens estimados, no en bytes (no hay límite de tamaño de body).
- En el TUI las líneas se colorean por nivel (ERROR rojo, WARN naranja,
  NOTICE cian, DEBUG tenue); la selección prevalece sobre el color.

### Integración con Ginapse

| Variable | Uso |
|---|---|
| `GINAPSE_ENABLED` | Activa la memoria (cualquier valor salvo `false`) |
| `GINAPSE_BINDING_URL` | URL base del Worker (modo `worker`, por defecto) |
| `GINAPSE_LOCAL_URL` | URL base alternativa (útil para `ginapse serve`) |
| `GINAPSE_MODE` | `worker` (default): `/internal/mem/*` + HMAC; `go-serve`: `/api/*` + bearer |
| `GINAPSE_INTERNAL_HMAC` | Secreto HMAC compartido con ginapse-cf (firma cada RPC interna) |
| `GINAPSE_INTERNAL_HMAC_PREVIOUS` | Secreto anterior, para rotación (el server lo acepta) |
| `GINAPSE_TOKEN` | Bearer token para `ginapse serve` (modo `go-serve`) |

El proxy reenvía ahora `X-Ginapse-Session-Keep-Alive` como
`POST /internal/mem/session/keep-alive` (o `/api/sessions/keep-alive`) y cierra
la sesión con `/internal/mem/session/end` (o `/api/sessions/<id>/end`), además
de inyectar `/mem/context` como mensaje system. Todo es *fail-open*: si Ginapse
falla, la petición al LLM continúa.

## Endpoint WebSocket

`/api/websocket/:processId` implementa el handshake y las tramas de texto
minimalistas de RFC 6455 con `net/http.Hijacker`, sin añadir dependencias.

## Respuestas con herramientas de NIM

`internal/providers/response.go` clasifica cada respuesta 200 como texto,
`tool_call`, mixta o vacía. Solo se rechaza la vacía (422
`upstream_malformed_response`); una respuesta con `content: null` y
`tool_calls` válidos se acepta y normaliza:

- `content` se convierte a `""` cuando hay tool calls;
- cada tool call recibe `id`, `type: "function"`, `function.name` y
  `function.arguments` como string JSON (objetos se serializan, ausentes → `{}`).

Los deltas de `tool_calls` en streaming se convierten a bloques `tool_use` en
`/v1/messages` y se contabilizan en las métricas de tokens/s. Las definiciones
`tools`/`tool_choice` del harness se reenvían siempre, incluso en modelos cuyo
defaults marca `supportsToolCalling: false`.

El proxy acepta además la forma sin token `/v1/chat/completions` (y
`/v1/messages`, `/v1/models`) cuando `PROXY_API_KEY` no está configurada; con
la clave configurada, esas rutas devuelven 401 como el resto. NIM no distingue entre requests con y sin herramientas a efectos de su
cuota: el proxy aplica un presupuesto local por debajo del techo de 40 req/min.

### Presupuesto NIM y tool calls

| Variable | Default | Descripción |
|---|---|---|
| `NVIDIA_MAX_REQUESTS_PER_MINUTE` | `32` | Presupuesto local (80% del límite real de 40 rpm de NIM) **y techo duro** de llamadas HTTP reales por minuto, contando también los reintentos 502/503/504 y recheck del circuito justo antes de cada envío. Ninguna petición puede superar 32 envíos reales/minuto (8 de margen bajo el máximo de 40). |

### Techo duro de envíos a NVIDIA

Además de la reserva de slots, `Limiter.TryDispatch` se ejecuta **inmediatamente antes de cada `httpClient.Do`** (una vez por intento, incluidos reintentos): cuenta los envíos reales en una ventana deslizante de 60 s y los limita a `NVIDIA_MAX_REQUESTS_PER_MINUTE` (32 por defecto). También vuelve a comprobar el circuito en ese instante, así que una petición reservada antes del 429 no se envía después de que el circuito se abra. Si se alcanza el techo: `[ratelimit] UPSTREAM CEILING provider=nvidia sent=32 ceiling=32 retryAfterMs=... — no request sent to NVIDIA API`, denegación local `local_rate_limited` con `X-RateLimit-Reason: upstream_ceiling`. Verificado con un upstream que devuelve 503: con techo=3, un solo request que reintenta 5 veces solo generó 3 llamadas reales; la 4ª fue denegada localmente.

Cada intento admitido ahora deja una línea operativa en el panel LOGS del TUI y
en `<LOG_DIR>/proxy-llms.log`, incluso con `DEBUG=false`, por ejemplo:
`[ratelimit] dispatch provider=nvidia requestId=abc123 sent=7/32 window=60s`.
`sent` cuenta los intentos salientes a NVIDIA dentro de la ventana móvil justo
antes de cada envío; los reintentos cuentan por separado. Una denegación local
no incrementa el contador. Así se puede consultar el log inmediatamente
anterior a un 429 de NVIDIA y ver cuántos intentos había admitido el proxy.
| `NIM_CIRCUIT_TTL_MS` | `2400000` | Duración del circuit breaker al recibir un 429 real de NIM (40 min: la penalización real). Un 429 repetido mientras está abierto **no reinicia** el plazo; reduce el valor solo si conoces otra penalización upstream. |

Cada petición HTTP consume un slot. Además:

- cada `tool_result`/`function_call_output` **nuevo** que el harness reenvía
  (solo los que van después del último mensaje `assistant`; el historial viejo
  ya se cobró al generarse) consume un slot extra **antes** de la petición
  (`ReserveWithCost`);
- cada `tool_call` generado por NIM consume un slot extra **después** de la
  respuesta (non-streaming: al normalizar; streaming: al terminar el SSE).

Así un ciclo herramienta→resultado cuesta 3 slots (respuesta + tool call +
tool result) en lugar de 2, dejando margen antes de llegar a los 40/min reales.
El circuit breaker solo se abre cuando NIM devuelve 429. El 429 que recibe el
cliente anuncia `Retry-After: 2400` (el `NIM_CIRCUIT_TTL_MS` completo), porque
la respuesta genérica de NIM no trae cabecera y el default anterior era 60 s:
los clientes reintentaban al minuto y llegaban en ráfaga justo al vencer el
plazo. Durante el cooldown las denegaciones locales devuelven el **tiempo
restante** en `Retry-After`, así que un cliente que insista siempre recibe un
plazo válido. El harness no necesita interpretarlo para evitar la sobrecarga
porque el gate local ya la evita.

### Watchdog y límites de contexto

| Variable | Default | Descripción |
|---|---|---|
| `NIM_STREAM_IDLE_TIMEOUT_MS` | `600000` | Si un stream SSE no envía bytes en este tiempo, se aborta (`stream_idle_timeout`). 10 min por defecto porque NIM puede pensar minutos (observados 318s) antes de emitir tool_calls sin chunks; solo atrapa streams muertos de verdad. |
| `NIM_SLOT_DELAY_MS` | `2500` | Espaciado entre slots de cuota. La reserva admitida se espera realmente antes del envío (`[id] waiting ...ms for scheduled NIM slot`), con tope `NIM_MAX_QUEUE_DELAY_MS`. |
| `NIM_MAX_QUEUE_DELAY_MS` | `600000` | Espera máxima (10 min) antes de devolver 429 local por falta de slots; limita también la espera del slot ya admitido; bájalo solo si tus clientes tienen timeouts más cortos. |

### Esperar antes que sobrepasar el límite

Cuando los slots locales están llenos (`quota_full`, `queue_full`,
`concurrency_limit`) o se alcanza el techo duro de envíos (`upstream_ceiling`),
la request **espera y reintenta** la reserva/el envío hasta que se libera un
slot, con tope `NIM_MAX_QUEUE_DELAY_MS` (10 min por defecto) y respetando la
cancelación del contexto. Se registra en INFO (`[id] waiting ...ms for a local
NIM slot / upstream dispatch slot`). Agotado el tope se devuelve la
denegación local de siempre (429 + `Retry-After`), nunca más tráfico hacia
NVIDIA del permitido. **Excepción**: `circuit_open` (429 real de NVIDIA) no se
espera — la penalización es de 40 min y la request se deniega de inmediato.
Verificado en vivo con cupo 2: la tercera request tardó ~4 s en esperar (tope
configurado) antes de recibir el 429 local, sin llegar a NVIDIA.

Además, la reserva admitida se **espera** antes del `httpClient.Do`: `TryDispatch`
solo cuenta peticiones en una ventana de 60 s pero no las espacia, y el log mostró
6 despachos en 172 ms (`sent=6/32`) seguidos de un 429 real de NIM. Con el espera
activa, esos mismos 6 envíos quedan separados por `NIM_SLOT_DELAY_MS`, por lo que
el burst que dispara la penalización no llega al gateway. Si el contexto se cancela
durante esa espera se libera el lease.
| `NIM_MAX_CONCURRENT` | `2` | Leases simultáneos por proveedor. Reducido de 6 a 2 porque el burst de streams largos con un presupuesto alto de `max_tokens` es lo que dispara el 429 de NIM, no el total de rpm. |
| `NIM_MAX_CONTEXT_TOKENS` | `200000` | Rechaza (400) cuando el contexto estimado supera estos tokens. Estimación propia (~4 caracteres/token en latin, 1 por rún CJK) sobre todos los mensajes, tool calls y tool results. No hay límite en bytes: el contexto se mide en tokens. |

El límite de contexto se mide en **tokens estimados**, no en número de mensajes:
`internal/utils/tokens.go` (`EstimateTokens` / `EstimateContext`) calcula el
total del contexto y el del último mensaje enviado. Cada request deja un
`DEBUG [context] messages=N estTokens=X lastMessageTokens=Y maxTokens=Z`; si se
supera el máximo, `WARN [context] request rejected: ...` + `400`. La última
estimación también aparece en `GET /debug/slots` (campo `context`) y en el
panel derecho del TUI: `contexto: X/Y tokens (Z%) msgs=N último=M`.

### TUI de slots (por defecto)

No hay un segundo ejecutable. Al arrancar sin argumentos, el proxy levanta el
servidor y muestra el TUI en la misma consola. `--notui` deja solo el servidor:

```bash
./bin/proxy-llms                                          # servidor + TUI
./bin/proxy-llms --notui                                  # solo servidor
./bin/proxy-llms --config ./config.env tui                # solo monitor de un proxy ya corriendo
PROXY_URL=http://host:8787 ./bin/proxy-llms tui nvidia     # monitor remoto
TUI_REFRESH_MS=1000 ./bin/proxy-llms                      # refresco más rápido
```

El subcomando `tui` (sin `--notui`) es solo el monitor: **no inicia servidor**,
por si quieres ver un proxy remoto o ya levantado.

La pantalla se divide en dos paneles:

- **Izquierda — LOGS**: dividido en dos zonas. Arriba, el log en vivo con
  **wrap automático** (las líneas largas ocupan varias líneas en vez de
  cortarse) y una **barra de desplazamiento** a la derecha (`█` posición
  visible, `│` pista). El **cursor se mueve libremente** entre las líneas:
  `↑`/`↓` (o `k`/`j`), `PgUp`/`PgDn`, `Home`/`End`, rueda del ratón o clic
  directo en una línea. La línea bajo el cursor se resalta. La **selección**
  se hace con `shift+↑`/`shift+↓` o **arrastrando el ratón** (modo cell-motion):
  se marca exactamente el texto arrastrado, **a nivel de caracteres** (las
  líneas largas envueltas se tienen en cuenta: el clic y el arrastre se
  traducen a línea + columna dentro del log); `c` copia la selección y `a`
  todo el log al portapapeles del terminal vía OSC52 (`tea.SetClipboard`).
  `Esc` limpia la selección. Abajo, una barra de **botones** (clicables con
  ratón o `Tab`+`Enter`): `Copiar todo` (`a`), `Copiar sel.` (`c`), `Salir`
  (`q`). El log sigue automáticamente el final; al subir con el cursor, deja
  de seguir hasta que vuelves a la última línea.
- **Derecha — SLOTS**: la ventana deslizante en tiempo semi-real como
  **matriz horizontal** (máx. 10 slots por fila; p. ej. 32 slots = 3 filas de
  10 + 1 de 2, los más antiguos a la izquierda/arriba porque son los que
  antes liberan cuota), con leyenda `■` request, `◆` tool_result, `★`
  tool_call, `·` libre; además `used/free`, `inflight`,
  envíos reales a NVIDIA en los últimos 60 s (`NVIDIA: 7/32 | 60s | -1 en 43s`) y cuenta
  atrás para que el intento más antiguo salga de esa ventana,
  circuito, contexto estimado y último request con métricas.

Se actualiza cada 2 s por defecto (`TUI_REFRESH_MS`). `q` o `Ctrl-C` salen;
`Esc` limpia la selección. Si no hay TTY (systemd, Docker, redirección a archivo), el binario
cae automáticamente a modo headless y sigue sirviendo peticiones. El endpoint
`/debug/slots` también está disponible como JSON para otros dashboards.

Implementado con Bubble Tea v2 + Bubbles v2 (viewport) + Lip Gloss v2, desde
`charm.land/*` (las versiones recomendadas, no los módulos `github.com/charmbracelet/*`
ya deprecados). Declaradas en `go.mod`:

```bash
go get charm.land/bubbletea/v2@latest
go get charm.land/bubbles/v2@latest
go get charm.land/lipgloss/v2@latest
```
