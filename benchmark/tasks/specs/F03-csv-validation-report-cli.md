# F03 — Add non-throwing CSV validation report and CLI `validate-csv` subcommand

- **Category**: `feature`
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/csv.ts`, `src/cli.ts`, `test/csv.test.ts`, `test/cli.test.ts`
- **Estimated human baseline**: `40 min`
- **Max correction rounds**: `2`

## Prompt

In `benchmark/repo-a`:
1. Add `validateOrderCsv(csvText: string): CsvValidationReport` in `src/csv.ts` returning `{ valid: boolean; rows: OrderCsvRow[]; errors: CsvValidationError[] }` where each `CsvValidationError` has `{ line: number; field: string; message: string }`.
   - Do not abort on the first malformed row; collect all row-level errors in ascending line order.
   - If the header is invalid, report a header error on line `1` (`field: "header"`) and return `valid: false`.
2. Add a `validate-csv <orders.csv>` subcommand in `src/cli.ts`:
   - Print JSON representation of the validation report to `stdout`.
   - Return exit code `0` when `valid === true`, exit code `2` when `valid === false`, and exit code `1` (with stderr message) for missing CLI argument or unreadable file.
3. Add unit tests in `test/csv.test.ts` and CLI tests in `test/cli.test.ts`.

## Acceptance Criteria

- [ ] `validateOrderCsv` reports all invalid rows in a multi-error CSV without throwing.
- [ ] CLI `validate-csv <file>` returns exit code `0` on valid CSV and exit code `2` on invalid CSV, emitting structured JSON on `stdout`.
- [ ] Usage/I/O errors on `validate-csv` return exit code `1` on `stderr`.
- [ ] Existing `parseOrderCsv` and CLI commands remain backward-compatible.
- [ ] `npm --prefix benchmark/repo-a test` and `npm --prefix benchmark/repo-a run lint` exit `0`.
