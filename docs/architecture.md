# Arquitectura — Fragua (Piloto Self-Hosted)

## Flujo extremo a extremo

```text
[Panel/API + Orquestador local (Go)]
            │
            ▼
  [Worker propio (Go, concurrencia = 1)]
            │
            ▼
[Entorno aislado efímero: Lima/VZ ARM64] ◄── Aprobado en SMA-159 (4 vCPU, 6 GiB RAM, 40 GiB disco)
     │             │
     ▼             ▼
[Modelos API]  [Herramientas locales controladas (UID 2000, sin red, sin host mounts)]
                   │
                   ▼
        [Diff local validado]
                   │
                   ▼ (aprobación humana requerida para acciones críticas)
     [Publicación de PR aprobada]
                   │
                   ▼
      [GitHub CI independiente]
                   │
                   ▼
          [Revisión humana]
```

## Límites y principios

1. **Ejecución local controlada**: agentes, archivos, comandos y pruebas corren en el host del usuario dentro del entorno aislado Lima/VZ. No se delega la ejecución ni los tests locales a ejecutores externos ni a servicios tipo Devin.
2. **Egreso consciente hacia APIs de modelos**: las llamadas a proveedores de modelos salen del equipo; el guardia de egreso en `internal/model` bloquea secretos y credenciales antes de cualquier envío.
3. **Contratos propios en Go**: la frontera entre orquestador, worker, herramientas, sandbox y proveedores de modelos se define mediante interfaces propias:
   - **`internal/model` (`SH0-03` / `SMA-160`)**: interfaz `Provider` sustituible, validación de `ToolCall`, guardia de secretos, contabilidad de tokens/USD y adaptador OpenAI + proveedor simulado.
   - **`internal/sandbox` + `infra/lima` (`SH0-05` / `SMA-162`)**: validación estática de plantilla Lima/VZ, ciclo efímero limpio por tarea, transferencia segura de snapshots/diffs (anti path-traversal/symlinks) y aislamiento estricto de credenciales.
   - **`internal/state` (`SH0-06` / `SMA-163`)**: persistencia local durable, leases, exclusión mutua y estados `interrupted` / `unknown` sin falsos éxitos.
   - **`internal/worker` (`SH0-07` / `SMA-165`)**: bucle acotado modelo → validación → herramienta local → resultado con presupuestos y aprobaciones previas.
4. **Decisión de aislamiento (`SMA-159` — Done 2026-12-06)**:
   - Host inventariado: Apple Silicon ARM64 (macOS con `kern.hv_support=1`, 24 GB RAM).
   - Runtime aprobado: **Lima/VZ (`Virtualization.framework`)**, Linux ARM64, 4 vCPU, 6 GiB RAM, 40 GiB disco virtual, concurrencia 1, separado de Docker Desktop/UTM cotidianos.
   - Controles obligatorios (`SMA-162` / `SMA-169`): sin montajes de `$HOME`, sin socket Docker, sin SSH agent forwarding, ejecución de código como usuario sin privilegios (`UID 2000`, `NoNewPrivs=1`), red bloqueada por defecto y parada completa del entorno.
5. **Validación externa independiente**: GitHub Actions verifica cada PR como control independiente; no reemplaza la ejecución ni las pruebas locales del worker.
6. **Topología de piloto**: 1 host, 1 repositorio TypeScript sintético de prueba (`benchmark/`), 1 implementador, concurrencia inicial `1`.
