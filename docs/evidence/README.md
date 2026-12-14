# Evidencia del piloto

En **Fragua**, `Done` requiere prueba documentada. Toda ejecución o verificación vinculada a `SH0-01`..`SH0-20` debe registrar evidencia redactada y un resultado explícito.

## Estados de resultado permitidos

- `aprobado`: cumple el criterio verificable con prueba reproducible.
- `fallido`: se ejecutó la verificación y no cumplió el criterio esperado.
- `no verificable`: faltan prerrequisitos, entorno o evidencia suficiente para concluir.

## Checklist de redacción antes de guardar evidencia

- [ ] Sin tokens, API keys, cookies, credenciales ni secretos de entorno.
- [ ] Sin rutas privadas innecesarias ni datos sensibles de terceros/producción.
- [ ] Registro de consumo de API/CI (si aplica) anotado desde la primera llamada.

## Plantilla sugerida (`SH0-XX-sma-YYY.md`)

```markdown
# SH0-XX / SMA-YYY — <Título>

- **Fecha**: YYYY-MM-DD
- **Resultado**: aprobado | fallido | no verificable
- **Costo registrado (USD)**: 0.00 (modelos: 0.00, CI/infra: 0.00)

## Qué se verificó
<Resumen conciso del alcance probado>

## Comandos / pasos ejecutados
<Pasos reproducibles>

## Evidencia redactada
<Salida relevante, enlaces a PR/CI o capturas redactadas>

## Riesgos o hallazgos
<Hallazgos, desviaciones o bloqueos>
```
