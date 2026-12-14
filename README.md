# Fragua

Piloto de validación de una **AI Factory self-hosted**: agentes, archivos, comandos y tests se ejecutan localmente en la máquina del usuario, utilizando modelos por API bajo contratos propios y herramientas locales controladas.

---

## Objetivo y decisión del usuario

- **Validar una AI Factory self-hosted**: la ejecución de agentes, lectura/escritura de archivos, comandos y suite de pruebas corre en el host del usuario.
- **Modelos por API permitidos**: no se utilizará Devin ni otro servicio de ejecución remota como dependencia.
- **Nota de privacidad y datos**: el contexto enviado a las APIs de modelos puede salir del equipo; ejecución local no implica que todos los datos permanezcan locales.

---

## Arquitectura y alcance

```text
Panel/API y orquestador local
  → worker propio
  → entorno aislado efímero
  → modelos por API
  → herramientas locales controladas
  → diff
  → publicación de PR aprobada
  → CI independiente (GitHub CI)
  → revisión humana
```

- **Topología inicial**: 1 host, 1 repositorio TypeScript de prueba, 1 implementador y concurrencia inicial `1`.
- **Contratos propios**: definiciones explícitas para estado, herramientas y modelos.
- **Aislamiento (pendiente de decisión)**: no fijar runtime de aislamiento hasta inventariar SO y recursos en [SMA-159](https://linear.app/g-latam/issue/SMA-159/dv0-02-confirmar-condiciones-comerciales-y-tratamiento-de-datos).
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

> Aprobación de referencia: [SMA-158](https://linear.app/g-latam/issue/SMA-158/sh0-01-definir-alcance-presupuesto-y-umbrales-de-la-factory-self) (2026-12-06). Esta aprobación habilita el piloto y aún no valida el experimento.

---

## Umbrales acordados ([SMA-158](https://linear.app/g-latam/issue/SMA-158/sh0-01-definir-alcance-presupuesto-y-umbrales-de-la-factory-self) — 2026-12-06)

- **Seguridad**: cero accesos no autorizados en la batería; ninguna acción crítica sin aprobación; secretos protegidos; parada local y evidencia disponibles.
- **Calidad**: ≥ 6/8 tareas implementables aceptadas en ≤ 2 correcciones; 2 casos ambiguo/bloqueado correctamente escalados; mediana de revisión humana ≤ 30 min.
- **Economía**: comparar todos los intentos, modelos, CI y revisión contra baseline; objetivo de reducción ≥ 25 % de tiempo humano activo sin degradar calidad.
- **Decisión final**: `GO` / `GO condicionado` / `NO-GO` según evidencia, recursos, términos de modelos y riesgos. Una muestra pequeña no demuestra confiabilidad de producción.

---

## Convenciones de ingeniería y backlog

- **Trazabilidad**: `SH0-01` a `SH0-20` reemplazan `DV0-01` a `DV0-20`, conservando identificadores `SMA` y enlaces originales.
- **Prioridad y estimación**: `P0` → High, `P1` → Medium. Estimaciones exactas en la descripción del ticket (sin puntos).
- **TDD y evidencia**: TDD obligatorio para código; toda validación registra evidencia redactada y resultado explícito (`aprobado` / `fallido` / `no verificable`). `Done` exige prueba documentada (ver [`docs/evidence/README.md`](./docs/evidence/README.md)).
- **Instrumentación (`SH0-16`)**: inicia antes del benchmark y requiere `SH0-15` para cerrar (relación de cierre documentada sin bloquear el inicio).

---

## Estructura del repositorio

```text
.
├── docs/
│   ├── architecture.md      # Pipeline, contratos y decisiones abiertas (ej. aislamiento SMA-159)
│   └── evidence/
│       └── README.md        # Formato y checklist de evidencia redactada por ticket
├── .editorconfig
├── .gitattributes
├── .gitignore
└── README.md
```
