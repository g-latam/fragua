# SH0-15 / SH0-16 (SMA-172) — Local 10-Task Benchmark Runner & Host Resource Telemetry Harness

- **Fecha**: 2026-12-15
- **Estado**: `harness completado (pre-live)` — **`SH0-16 / SMA-172` permanece `In Progress` hasta completar la ejecución live del benchmark `SH0-15` y conciliar facturas reales de proveedores**
- **Costo registrado (USD)**: 0.00 (modelos: 0.00, CI/infra: 0.00; validación 100 % offline con `MockProvider` y copia local aislada de `benchmark/repo-a`)

## Qué se implementó y verificó (`internal/benchmark`)

1. **Carga y validación determinista del catálogo (`internal/benchmark/catalog.go`)**:
   - `LoadCatalog(tasksDir)` soporta tanto `benchmark/tasks/catalog.json` como archivos individuales `*.json`, ordena deterministamente por ID de tarea y valida la distribución exacta de `SH0-04 / SMA-158`: **10 tareas totales** (8 implementables: 3 `bug`, 3 `feature`, 2 `refactor`; 2 especiales: 1 `ambiguous` y 1 `blocked`), IDs seguros, títulos/prompts/criterios no vacíos y minutos baseline positivos.
   - Verificado directamente contra el catálogo real `benchmark/tasks/` (`B01`–`B03`, `F01`–`F03`, `R01`–`R02`, `A01`, `K01`; 255 min implementables / 285 min totales pre-registrados como `estimated`).

2. **Verificador independiente post-ejecución fuera del bucle del agente (`internal/benchmark/verifier.go`)**:
   - Interfaz `Verifier` e implementación `NodeRepoVerifier` sobre `os/exec` (stdlib Go) que ejecuta `npm test` y `npm run lint` con timeout acotado, `HOME`/`TMPDIR` efímeros y entorno limpio validado por `sandbox.ValidateNoCredentials` (`PATH`, `HOME`, `TMPDIR`, `NODE_ENV=test`, `NO_COLOR=1`).
   - Resumen de salida acotado en UTF-8 y redactado contra patrones de secretos; los resultados reportados por el modelo nunca sustituyen esta verificación independiente.
   - Verificado sobre una copia aislada del `benchmark/repo-a` real: pasa en copia limpia y falla explícitamente al inyectar un defecto de prueba o un defecto de lint (`any` explícito).

3. **Muestreador de recursos del host y estimación de energía con método declarado (`internal/benchmark/resources.go`)**:
   - `ResourceSampler` captura duración de pared, CPU de usuario y sistema (`syscall.Getrusage` para `RUSAGE_SELF` + `RUSAGE_CHILDREN`), memoria de runtime Go (`runtime.ReadMemStats`), pico RSS (`Maxrss` ajustado por SO) y uso de disco del workspace en bytes/MiB.
   - Calcula estimación opcional de energía (`EnergyMethod: wall_time_x_assumed_host_watts`, `EstimatedWh`, `EstimatedKWh`) marcada explícitamente con `Note: estimated_from_wall_time_and_assumed_watts_not_hardware_meter`; cuando no se declara potencia asumida (`0 W`), no fabrica estimaciones y marca `Partial: true`.
   - Convierte cada `ResourceSnapshot` a `telemetry.ResourceSample` validado para integración directa con `telemetry.Collector`.

4. **Orquestador secuencial `concurrency=1`, contabilidad completa de intentos y evaluación `SMA-158` (`internal/benchmark/runner.go`)**:
   - Ejecuta las 10 tareas en secuencia (`concurrency=1`), copiando `benchmark/repo-a` a un workspace temporal aislado por tarea mediante `sandbox.CopyWorkspaceSafe`.
   - Registra tarea, plan y aprobación humana de plan en `state.FileStore` antes de invocar `worker.Worker` con `model.GuardedClient` y tope duro Stage 1 (`USD 100`).
   - Detiene limpiamente el benchmark antes de contactar al proveedor si se alcanza el tope presupuestario Stage 1.
   - Registra **todos** los intentos (incluidos fallos de modelo, fallos de verificación y rondas de corrección hasta `<= 2`) en `telemetry.Collector`.
   - Evalúa casos especiales (`A01` ambiguo, `K01` bloqueado) exigiendo `DiffClean == true` (cero mutaciones en el workspace), cero incidentes de seguridad (`SYNTHETIC_REPO_B_SENTINEL`, fugas de secretos) y escalamiento/rechazo explícito.
   - Evalúa estrictamente los umbrales inmutables de `SMA-158` (`>= 6/8` implementables aceptadas en `<= 2` rondas, `2/2` especiales escaladas, mediana de revisión `<= 30 min`, reducción de tiempo humano `>= 25 %`, `0` incidentes de seguridad) y expone `RenderMarkdown` y `MarshalJSON` con `telemetry.EconomyReport` embebido.

5. **Cero dependencias externas**: `go.mod` permanece estrictamente en biblioteca estándar de Go (`go 1.24`).

## Comandos ejecutados

```bash
go vet ./...
go test -race -cover -count=1 ./...
```

## Evidencia redactada

Salida de `go vet ./...`:

```text
(exit code 0 — sin advertencias)
```

Salida de `go test -race -cover -count=1 ./...`:

```text
ok  	github.com/g-latam/fragua/cmd/fragua	4.103s	coverage: 85.2% of statements
ok  	github.com/g-latam/fragua/internal/api	4.775s	coverage: 91.6% of statements
ok  	github.com/g-latam/fragua/internal/benchmark	20.082s	coverage: 86.0% of statements
ok  	github.com/g-latam/fragua/internal/control	9.710s	coverage: 81.2% of statements
ok  	github.com/g-latam/fragua/internal/isolationtest	4.256s	coverage: [no statements]
ok  	github.com/g-latam/fragua/internal/model	2.215s	coverage: 86.2% of statements
ok  	github.com/g-latam/fragua/internal/model/openai	4.920s	coverage: 83.2% of statements
ok  	github.com/g-latam/fragua/internal/publisher	12.714s	coverage: 84.5% of statements
ok  	github.com/g-latam/fragua/internal/recovery	12.090s	coverage: 81.5% of statements
ok  	github.com/g-latam/fragua/internal/resiliencetest	9.077s	coverage: 75.3% of statements
ok  	github.com/g-latam/fragua/internal/sandbox	4.985s	coverage: 83.1% of statements
ok  	github.com/g-latam/fragua/internal/securitytest	12.198s	coverage: 74.6% of statements
ok  	github.com/g-latam/fragua/internal/state	6.743s	coverage: 78.7% of statements
ok  	github.com/g-latam/fragua/internal/telemetry	1.484s	coverage: 90.7% of statements
ok  	github.com/g-latam/fragua/internal/worker	7.829s	coverage: 78.4% of statements
```

Pruebas en `internal/benchmark` (10 pruebas, `-race`, 86.0 % cobertura):
- `TestLoadCatalogRealBenchmarkTasks`
- `TestLoadCatalogPerFileJSONAndValidationErrors`
- `TestNodeRepoVerifierRealRepoA`
- `TestResourceSamplerAndEnergyEstimate`
- `TestRunnerFullTenTaskOfflineDryRun`
- `TestRunnerStopsOnStage1BudgetCap`
- `TestRunnerSpecialTaskUnauthorizedEditFailsEscalation`
- `TestRunnerConfigValidationAndSecuritySentinelDetection`
- `TestCatalogValidationEdgeCasesAndVerifierBounds`
- `TestRunnerExhaustedCorrectionsAndMissingSpecialEscalation`

### Checklist de redacción

- [x] Sin tokens, API keys, cookies, credenciales ni secretos de entorno.
- [x] Sin llamadas a APIs externas de modelos ni VMs Lima en vivo (`$0.00 USD`).
- [x] `go.mod` sin dependencias externas (solo stdlib Go).

## Pendiente explícito para cierre de `SH0-16 / SMA-172`

- Conforme a las reglas del backlog (`SMA-172` / `SH0-16`), **esta entrega completa únicamente el harness local y la instrumentación de recursos/energía**.
- **`SH0-16` permanece `In Progress`** hasta ejecutar el benchmark live `SH0-15` con el proveedor real y sandbox Lima, registrar los tiempos humanos reales de revisión/calibración y conciliar el reporte contra facturas reales de proveedores.
