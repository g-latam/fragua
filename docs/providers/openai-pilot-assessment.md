# Evaluación de proveedor de modelos — OpenAI API (Piloto Fase 0)

- **Ticket**: `SH0-03` / `SMA-160`
- **Fecha**: 2026-12-14
- **Alcance**: Piloto self-hosted Fragua Fase 0 (repositorio sintético TypeScript, cero datos/secretos de producción)
- **Estado**: Contrato y adaptador validados offline (`$0.00` gastados); activación en vivo condicionada al checklist comercial/legal de la sección 5.

---

## 1. Posición arquitectónica y sustituibilidad

Fragua aísla la capa de modelos detrás del contrato propio `internal/model.Provider` sin dependencias externas ni SDKs propietarios (`go.mod` solo usa biblioteca estándar de Go):

- **Contrato agnóstico** (`internal/model/contract.go`): `Provider`, `Request`, `Response`, `ToolDefinition`, `ToolCall`, `Usage`, `CostUSD` y errores tipados (`ErrRateLimited`, `ErrTimeout`, `ErrBudgetExceeded`, `ErrInvalidToolCall`, `ErrSecretDetected`, `ErrProviderUnavailable`, `ErrAuthFailed`, `ErrInvalidRequest`).
- **Cero autoridad directa del modelo**: toda respuesta con `ToolCall` pasa por `ValidateToolCalls` (allowlist explícita, JSON estricto, campos requeridos, rechazo de campos desconocidos y validación de tipos) antes de tocar herramientas locales.
- **Adaptador sustituible** (`internal/model/openai/adapter.go`): cliente HTTP estándar sobre Chat Completions (`POST /chat/completions`) con `BaseURL`, `Model` y `HTTPClient` configurables. Cambiar a otro proveedor solo requiere implementar `model.Provider`.
- **TDD offline determinista** (`internal/model/mock.go`): `MockProvider` + `GuardedClient` permiten desarrollar y verificar el worker sin consumo de API.

---

## 2. Mapa de egreso de datos

Ejecutar el worker localmente **no implica que el contexto permanezca local**: los prompts enviados a la API de OpenAI salen del host. El guardia `ScanRequestForSecrets` en `internal/model/guard.go` inspecciona todo payload saliente **antes** de despachar la solicitud HTTP.

| Categoría de datos | ¿Sale del host? | Control aplicado en Fragua |
| --- | --- | --- |
| Prompts de tarea sintética, fragmentos de código del benchmark y definiciones de herramientas (`tools`) | **Sí** (hacia `BaseURL` del proveedor) | Solo código sintético de `benchmark/`; revisión de payload vía `Request.Validate()` y `ScanRequestForSecrets` |
| Salidas de herramientas locales reenviadas como mensajes `role: "tool"` | **Sí** (en el siguiente turno) | Escaneadas por `ScanRequestForSecrets` antes de cada envío; nunca se incluyen credenciales en error logs |
| Claves API (`sk-...`), tokens GitHub (`ghp_...`, `github_pat_...`), AWS (`AKIA...`, `AWS_SECRET_ACCESS_KEY`), llaves privadas PEM, tokens `Bearer`, asignaciones `.env` sensibles | **Bloqueado antes de salir** | `GuardedClient` detiene la llamada con `ErrSecretDetected` sin contactar al proveedor y registra el intento fallido sin exponer el secreto |
| Ejecución de archivos, shell, build y tests locales | **Nunca** | Permanece en el host dentro del entorno aislado efímero Lima/VZ (`SH0-05`) |
| Credenciales de GitHub/SSH/host, `$HOME`, datos de producción | **Nunca** | Fuera de alcance de Fase 0; prohibido montar o inyectar en el entorno de ejecución |

---

## 3. Estructura de precios de referencia, presupuesto y rate limits

### Contabilidad explícita y topes de Fase 0 (`SMA-158`)

`internal/model/accounting.go` impone una tabla `PricingTable` explícita (USD por millón de tokens de entrada y salida; falla cerrado si un modelo no está tarifado) y contabiliza **todos los intentos**, incluidos los fallidos o bloqueados:

| Parámetro | Valor Fase 0 | Comportamiento en `Ledger` / `GuardedClient` |
| --- | --- | --- |
| **Tope duro etapa inicial** | **USD 100.00** (`DefaultBudgetPolicy`) | Rechaza nuevas llamadas (`ErrBudgetExceeded`) antes de contactar al proveedor si el gasto acumulado o el costo máximo estimado supera el límite |
| **Aviso obligatorio de revisión** | **USD 250.00** (`SoftWarningUSD`) | Marca `SoftWarningReached = true` para revisión obligatoria de gasto |
| **Techo máximo autorizado Fase 0** | **USD 350.00** (`Phase0CeilingUSD`) | `NewLedger` rechaza configuraciones con `HardCapUSD > 350` |
| **Contingencia** | +USD 150 (máx. USD 500) | Requiere nueva aprobación expresa fuera de la configuración por defecto |

### Estructura de precios de referencia (verificar tarifas vigentes antes de operar en vivo)

Los precios unitarios de API cambian periódicamente por modelo y modalidad; por diseño Fragua **no incrusta tarifas fijas de producción** en el adaptador, sino que exige inyectar una `PricingTable` verificada al momento de habilitar la ejecución:

- **Modelo rápido / bajo costo** (ej. familia `gpt-5-mini` / equivalente económico vigente): candidato principal para iteración y smoke tests del piloto.
- **Modelo de razonamiento mayor** (ej. familia `gpt-5` / equivalente vigente): reservado para casos complejos del benchmark si la etapa 1 valida calidad y presupuesto.
- **Facturación por intento**: incluso si el modelo devuelve un `ToolCall` inválido rechazado por `ValidateToolCalls`, el `Ledger` contabiliza los tokens facturados por el proveedor para evitar desviaciones de presupuesto.

### Manejo de rate limits, timeouts y fallos

- **HTTP `429`** → `model.ErrRateLimited` (preserva `Retry-After` en el diagnóstico para backoff controlado en el worker).
- **Timeout de contexto / red** → `model.ErrTimeout`.
- **HTTP `5xx` / error de transporte / JSON inválido / sin `choices`** → `model.ErrProviderUnavailable`.
- **HTTP `401`/`403`** → `model.ErrAuthFailed` (envuelve `model.ErrProviderUnavailable`) **sin reflejar el cuerpo de respuesta ni la API key**.
- **HTTP `400`/`422`** → `model.ErrInvalidRequest`.
- **Concurrencia inicial = `1`**: minimiza picos de RPM/TPM y facilita detener ejecuciones ante degradación.

---

## 4. Política de retención y no-entrenamiento vía API (resumen)

Según la política estándar publicada por OpenAI para uso de la **API comercial** (sujeta a verificación documental previa al uso en vivo):

- **No entrenamiento por defecto**: los datos enviados y recibidos a través de la API no se utilizan por defecto para entrenar modelos de OpenAI.
- **Retención operativa estándar**: OpenAI puede retener registros de solicitudes/respuestas por un período acotado (históricamente hasta 30 días) para monitoreo de abuso y operación, salvo que la organización cuente con **Zero Data Retention (ZDR)** habilitado contractualmente.
- **Mitigación de Fragua Fase 0**: el piloto utiliza exclusivamente repositorios sintéticos (`benchmark/`), sin código propietario de clientes ni datos/secretos de producción, sumado al bloqueo de secretos previo al egreso.

---

## 5. Checklist comercial y legal previo a habilitar llamadas en vivo

No ejecutar llamadas reales contra OpenAI API hasta completar y registrar evidencia de todos los puntos siguientes:

- [ ] **Términos vigentes verificados**: revisar y archivar versión/fecha de OpenAI *Business Terms* / *Services Agreement* y *API Data Usage Policies* aplicables a la organización.
- [ ] **Confirmación de no-entrenamiento y retención**: verificar en la consola de organización que el intercambio de datos para entrenamiento/evaluación esté desactivado y documentar si aplica retención estándar o ZDR.
- [ ] **Tarifas vigentes cargadas en `PricingTable`**: confirmar precios exactos por millón de tokens de entrada/salida para el/los modelos seleccionados y actualizar la configuración antes de la primera llamada.
- [ ] **Hard spend limit y facturación controlada**: configurar límite duro mensual en la consola del proveedor (≤ USD 100 etapa 1; ≤ USD 350 Fase 0) y **desactivar recargas automáticas (auto-recharge)**.
- [ ] **API key dedicada al piloto**: emitir una clave exclusiva de proyecto/piloto con permisos mínimos, almacenada fuera del repositorio y nunca montada dentro de la VM de ejecución del código.
- [ ] **Procedimiento de revocación y parada**: confirmar cómo rotar/revocar la clave y detener el worker local en caso de incidente o consumo anómalo.
- [ ] **Smoke test en vivo acotado**: tras aprobar los puntos anteriores, ejecutar 1 llamada mínima controlada con `fragua model smoke --provider openai --model gpt-5-mini --max-usd 0.05 --ledger <ruta>`, verificar registro inmediato en `Ledger` / `telemetry.Collector` y anexar evidencia redactada de costo real (`> 0.00` USD).
