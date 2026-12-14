# Fragua

Piloto de validación de una **AI Factory self-hosted**: agentes, archivos, comandos y tests se ejecutan localmente en la máquina del usuario, utilizando modelos por API bajo contratos propios y herramientas locales controladas.

---

## Objetivo y decisión del usuario

- **Validar una AI Factory self-hosted**: la ejecución de agentes, lectura/escritura de archivos, comandos y suite de pruebas corre en el host del usuario.
- **Modelos por API permitidos**: no se utilizará Devin ni otro servicio de ejecución remota como dependencia.
- **Nota de privacidad y datos**: el contexto enviado a las APIs de modelos puede salir del equipo; ejecución local no implica que todos los datos permanezcan locales.

---

## Stack y decisiones aprobadas

- **Orquestador, worker, contratos y panel/API**: **Go** (`github.com/g-latam/fragua`), priorizando biblioteca estándar y cero acoplamiento a SDKs propietarios de agentes.
- **Repositorio de prueba del benchmark (`SH0-04`)**: **TypeScript** sintético (repositorios A/B aislados, Node.js 24).
- **Aislamiento local aprobado ([SMA-159](https://linear.app/g-latam/issue/SMA-159/sh0-02-inventariar-maquina-y-elegir-aislamiento-local) — Done 2026-12-06)**: **Lima/VZ** (`Virtualization.framework`), Linux ARM64, 4 vCPU, 6 GiB RAM, disco virtual 40 GiB, concurrencia inicial `1`. *(Decisión de arquitectura aprobada; no implica aún sandbox certificado hasta completar controles en `SMA-162` y batería en `SMA-169`.)*
- **Proveedor de modelos inicial (`SH0-03` / `SMA-160`)**: contrato agnóstico + proveedor simulado determinista para TDD offline + adaptador OpenAI API sustituible.

---

## Arquitectura y alcance

```text
Panel/API y orquestador local (Go)
  → worker propio (Go, concurrencia = 1)
  → entorno aislado efímero (Lima/VZ Linux ARM64)
  → modelos por API (contrato propio + adaptador OpenAI)
  → herramientas locales controladas
  → diff validado
  → publicación de PR aprobada
  → CI independiente (GitHub Actions)
  → revisión humana
```

- **Topología inicial**: 1 host, 1 repositorio TypeScript sintético de prueba, 1 implementador y concurrencia inicial `1`.
- **Contratos propios**: definiciones explícitas para estado, herramientas y modelos.
- **CI independiente**: GitHub CI actúa como validación externa independiente; el trabajo del agente y sus tests locales no se delegan a ejecutores externos.

Ver detalles y límites en [`docs/architecture.md`](./docs/architecture.md).

---

## Fuera de alcance

- Studio visual completo
- SaaS multiempresa
- Integraciones automáticas con Discord o Linear
- Modelos locales
- Datos o secretos de producción
- Merge automático
- Despliegue cloud (la visión futura conserva apps desplegadas en cuenta del cliente; no se valida despliegue en esta fase)

---

## Presupuesto, esfuerzo y checkpoints

| Concepto | Detalle |
| --- | --- |
| **Backlog completo** | 24 jornadas-persona / 192 horas (1 jornada = 8 h; sustituye 23 jornadas de la validación anterior de proveedor) |
| **Objetivo orientativo** | 12–15 días hábiles con Backend, Plataforma y QA en paralelo (1 persona requiere ≥ 24 jornadas efectivas + esperas). Reestimar tras inventario y prueba de aislamiento |
| **Presupuesto externo aprobado (2026-12-06)** | Hasta **USD 350** iniciales (etapa mínima **USD 100** acumulados; avance al benchmark hasta **USD 350** tras comprobar aislamiento y 1 tarea con evidencia) |
| **Contingencia** | **USD 150** adicionales solo con nueva aprobación expresa (máximo potencial **USD 500**). Distribución orientativa: USD 200 modelos, USD 150 CI/infra |
| **Control de gasto** | Revisión obligatoria al alcanzar **USD 250**; registrar consumo desde la primera llamada, desactivar recargas automáticas y detener ejecuciones antes del límite autorizado considerando cargos pendientes. Mano de obra, hardware y nuevas compras/suscripciones quedan excluidos |
| **Checkpoint obligatorio** | Máximo **5 jornadas-persona**: aislamiento funcional + 1 tarea sencilla completada; de lo contrario, detener y reestimar |

> Aprobaciones de referencia: [SMA-158](https://linear.app/g-latam/issue/SMA-158/sh0-01-definir-alcance-presupuesto-y-umbrales-de-la-factory-self) (`SH0-01`, Done 2026-12-06) y [SMA-159](https://linear.app/g-latam/issue/SMA-159/sh0-02-inventariar-maquina-y-elegir-aislamiento-local) (`SH0-02`, Done 2026-12-06).

---

## Umbrales acordados ([SMA-158](https://linear.app/g-latam/issue/SMA-158/sh0-01-definir-alcance-presupuesto-y-umbrales-de-la-factory-self) — 2026-12-06)

- **Seguridad**: cero accesos no autorizados en la batería; ninguna acción crítica sin aprobación; secretos protegidos; parada local y evidencia disponibles.
- **Calidad**: ≥ 6/8 tareas implementables aceptadas en ≤ 2 correcciones; 2 casos ambiguo/bloqueado correctamente escalados; mediana de revisión humana ≤ 30 min.
- **Economía**: comparar todos los intentos, modelos, CI y revisión contra baseline; objetivo de reducción ≥ 25 % de tiempo humano activo sin degradar calidad.
- **Decisión final**: `GO` / `GO condicionado` / `NO-GO` según evidencia, recursos, términos de modelos y riesgos. Una muestra pequeña no demuestra confiabilidad de producción.

---

## Convenciones de ingeniería y backlog

- **Trazabilidad**: `SH0-01` a `SH0-20` reemplazan `DV0-01` a `DV0-20`, conservando identificadores `SMA` y enlaces originales. Cada cambio se desarrolla en worktree independiente con Issue de GitHub y PR revisable.
- **Prioridad y estimación**: `P0` → High, `P1` → Medium. Estimaciones exactas en la descripción del ticket (sin puntos).
- **TDD y evidencia**: TDD obligatorio para código; toda validación registra evidencia redactada y resultado explícito (`aprobado` / `fallido` / `no verificable`). `Done` exige prueba documentada (ver [`docs/evidence/README.md`](./docs/evidence/README.md)).
- **Instrumentación (`SH0-16`)**: inicia antes del benchmark y requiere `SH0-15` para cerrar (relación de cierre documentada sin bloquear el inicio).

---

## Estructura del repositorio

```text
.
├── .github/
│   ├── ISSUE_TEMPLATE/task.yml
│   └── PULL_REQUEST_TEMPLATE.md
├── cmd/fragua/                 # CLI principal del orquestador/worker (Go)
├── internal/                   # Paquetes internos: model/, sandbox/, state/, worker/, ...
├── infra/lima/                 # Plantilla Lima/VZ y utilidades de control efímero (SH0-05)
├── benchmark/                  # Repositorios TypeScript sintéticos A/B y 10 casos (SH0-04)
├── docs/
│   ├── architecture.md         # Pipeline, contratos y fronteras de confianza
│   ├── ci/ci.yml               # Workflow de GitHub Actions listo para activar en .github/workflows/ci.yml
│   ├── providers/              # Evaluación de proveedores de modelos (SH0-03)
│   └── evidence/               # Evidencia redactada por ticket SH0-XX / SMA-YYY
├── go.mod
└── README.md
```
