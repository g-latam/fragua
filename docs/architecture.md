# Arquitectura — Fragua (Piloto Self-Hosted)

## Flujo extremo a extremo

```text
[Panel/API + Orquestador local]
            │
            ▼
     [Worker propio] (concurrencia inicial = 1)
            │
            ▼
 [Entorno aislado efímero] ◄── runtime TBD hasta inventario SO/recursos (SMA-159)
     │             │
     ▼             ▼
[Modelos API]  [Herramientas locales controladas]
                   │
                   ▼
             [Diff local]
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

1. **Ejecución local controlada**: agentes, archivos, comandos y pruebas corren en el host del usuario. No se delega la ejecución ni los tests locales a ejecutores externos ni a servicios tipo Devin.
2. **Egreso consciente hacia APIs de modelos**: las llamadas a proveedores de modelos salen del equipo; nunca deben incluir secretos ni datos de producción.
3. **Contratos propios**: la frontera entre orquestador, worker, herramientas y proveedores de modelos se define mediante contratos propios para:
   - **Estado** (ciclo de vida de tareas, intentos, costos y parada local)
   - **Herramientas** (permisos, redacción de salida y aprobación de acciones críticas)
   - **Modelos** (interfaz uniforme, conteo de tokens/costo y control de presupuesto)
4. **Aislamiento desacoplado**: el runtime de aislamiento (contenedores, VMs ligeras, sandboxes de SO, etc.) se mantiene explícitamente sin fijar hasta completar el inventario de sistema operativo y recursos en [SMA-159](https://linear.app/g-latam/issue/SMA-159/dv0-02-confirmar-condiciones-comerciales-y-tratamiento-de-datos).
5. **Validación externa independiente**: GitHub CI verifica los PRs publicados como control independiente; no reemplaza la ejecución ni las pruebas locales del worker.
6. **Topología de piloto**: 1 host, 1 repositorio TypeScript de prueba, 1 implementador, concurrencia inicial `1`.
