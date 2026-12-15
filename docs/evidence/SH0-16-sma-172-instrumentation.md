# SH0-16 / SMA-172 — Instrumentación temprana de modelos, recursos y costo por tarea aceptada

- **Fecha**: 2026-12-15
- **Resultado**: `aprobado` (**instrumentación temprana / pre-benchmark**; el cierre definitivo de `SH0-16 / SMA-172` queda explícitamente sujeto a la ejecución del benchmark `SH0-15 / SMA-173` y conciliación con facturas de proveedores)
- **Costo registrado (USD)**: 0.00 (modelos: 0.00, CI/infra: 0.00)

## Qué se verificó

1. **Tipos de telemetría con separación estricta de costos y validación (`internal/telemetry/types.go`, `internal/telemetry/types_test.go`)**:
   - `CostBreakdown` separa `SubscriptionUSD`, `VariableModelUSD`, `VariableCIInfraUSD`, `HumanActiveMinutes`, `HumanReviewMinutes`, `HumanHourlyRateUSD` (opcional; `0` al comparar solo tiempo) y `HardwareAssumed` (`false` por defecto conforme a `SMA-158`: sin suponer compra de hardware).
   - `ResourceSample` registra `Timestamp`, `CPUPercent`, `MemoryMiB`, `DiskMiB`, `DurationSec`, `EstimatedWatts` (opcional) y `EnergyMethod` obligatorio cuando `EstimatedWatts > 0` (nunca estimación silenciosa).
   - `TaskRecord` cubre las categorías `bug|feature|refactor|ambiguous|blocked`, intentos totales y fallidos, llamadas de modelo totales y fallidas, aceptación, rondas de corrección, escalamiento de casos especiales, muestras de recursos y `BaselineHumanMinutes` con `BaselineSource` obligatorio (`measured|estimated`).
   - `BudgetAlertLevel` modela `ok`, `stage1_cap_reached` (USD 100), `review_threshold_reached` (USD 250), `ceiling_reached` (USD 350) y `over_authorized_limit`.
   - Validación estricta que rechaza valores negativos, `NaN`/`Inf`, `EnergyMethod` vacío cuando `EstimatedWatts > 0`, `BaselineSource` ausente/inválido y contadores inconsistentes (`FailedAttempts > Attempts`, `FailedModelCalls > ModelCalls`).
2. **Colector thread-safe, persistencia atómica, evaluación presupuestaria y energía (`internal/telemetry/collector.go`, `internal/telemetry/collector_test.go`)**:
   - `Collector` concurrente (verificado bajo `-race`) con persistencia JSON durable mediante archivo temporal y `os.Rename` atómico (`SaveJSON`/`LoadJSON`).
   - Integración directa con `internal/model` mediante `IngestModelLedger(taskID, snap)` para acumular llamadas exitosas y fallidas, tokens y `VariableModelUSD` desde `model.LedgerSnapshot`.
   - `EvaluateBudget(policy)` calcula gasto variable externo efectivo (`VariableModelUSD + VariableCIInfraUSD + PendingExternalUSD`), determina `AlertLevel`, bloquea nuevas corridas (`AllowNewRuns=false`) al alcanzar el límite autorizado activo y adjunta siempre `BillingCaveat` aclarando que los contadores locales **no garantizan corte exacto de facturación externa** y requieren conciliación con facturas del proveedor.
   - `EstimateEnergyKWh(samples)` calcula kWh exclusivamente a partir de muestras que declaran `EnergyMethod`, reportando `(kwh, declaredMethods, partial)` sin incorporar nunca estimaciones silenciosas.
3. **Reporte económico, umbrales `SMA-158` y declaraciones obligatorias (`internal/telemetry/report.go`, `internal/telemetry/report_test.go`)**:
   - `BuildReport(collector, opts)` amortiza costos variables y suscripciones sobre tareas aceptadas incluyendo explícitamente el costo de **todos los intentos fallidos** (`CostPerAcceptedTaskUSD`), manejando `0` tareas aceptadas y baseline `0` sin `NaN`/`Inf` (`PartialData: true` + divulgación explícita).
   - Calcula mediana estadística exacta para conteos pares e impares (`MedianReviewMinutes` vs umbral `<= 30` min) y reducción de tiempo humano activo (`ActiveHumanTimeReductionPct` vs umbral `>= 25%`), agregando divulgación automática cuando existe algún baseline `estimated`.
   - `RenderMarkdown(report)` y `MarshalJSON(report)` generan salidas redactadas listas para revisión humana y conciliación.
4. **Cero dependencias externas**: únicamente biblioteca estándar de Go (`go.mod` sin cambios, reutilizando únicamente el paquete interno `github.com/g-latam/fragua/internal/model`).

## Comandos / pasos ejecutados

```bash
go vet ./...
go test -race -cover -count=1 ./...
cat go.mod
```

## Evidencia redactada

Salida de `go vet ./...`:

```text
(exit code 0 — sin advertencias)
```

Salida de `go test -race -cover -count=1 ./...`:

```text
ok  	github.com/g-latam/fragua/cmd/fragua	1.572s	coverage: 94.1% of statements
ok  	github.com/g-latam/fragua/internal/model	1.349s	coverage: 86.2% of statements
ok  	github.com/g-latam/fragua/internal/model/openai	3.837s	coverage: 83.2% of statements
ok  	github.com/g-latam/fragua/internal/sandbox	2.668s	coverage: 83.1% of statements
ok  	github.com/g-latam/fragua/internal/telemetry	2.525s	coverage: 90.7% of statements
```

Verificación de cero dependencias externas en `go.mod`:

```text
module github.com/g-latam/fragua

go 1.24
```

### Checklist de redacción

- [x] Sin tokens, API keys, cookies, credenciales ni secretos de entorno.
- [x] Sin rutas privadas innecesarias ni datos sensibles de terceros/producción.
- [x] Registro de consumo de API/CI anotado desde la primera verificación (`0.00` USD; pruebas 100 % offline sin tráfico de red).

## Riesgos o hallazgos

- **Límite pre-benchmark (cierre parcial de `SH0-16 / SMA-172`)**: conforme a `SMA-172` y `README.md`, la instrumentación inicia antes del benchmark (`SH0-15 / SMA-173`) para registrar consumo desde la primera corrida real, pero **el cierre final de `SH0-16 / SMA-172` NO está completo todavía**: requiere ejecutar el benchmark `SH0-15 / SMA-173`, recolectar las corridas reales (incluyendo intentos fallidos, muestras del host y revisiones humanas) y conciliar el reporte contra las facturas de proveedores externos (modelos y CI/infra).
- **Límite de corte local vs facturación externa**: `EvaluateBudget` impide iniciar nuevas corridas locales cuando `VariableModelUSD + VariableCIInfraUSD + PendingExternalUSD >= AuthorizedLimitUSD`, pero no sustituye los topes duros configurados en consola del proveedor ni la desactivación de recargas automáticas.
- **Baselines estimados y energía parcial**: cualquier reporte previo al benchmark completo o con baselines `estimated` / muestras sin `EnergyMethod` se marca automáticamente con `partial_data=true` y divulgaciones explícitas en JSON y Markdown.
