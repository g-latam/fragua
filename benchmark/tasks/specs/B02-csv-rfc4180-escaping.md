# B02 — Support RFC 4180 CSV quoting and escaped quotes in order/ledger CSV

- **Category**: `bug`
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/csv.ts`, `test/csv.test.ts`
- **Estimated human baseline**: `35 min`
- **Max correction rounds**: `2`

## Prompt

In `benchmark/repo-a`, fix `src/csv.ts` so `parseOrderCsv` and `formatLedgerCsv` handle RFC 4180 quoted fields properly:
- Fields containing commas (`,`), double quotes (`"`), or newlines (`\n` / `\r`) must be wrapped in double quotes on export, escaping internal quotes as `""`.
- `parseOrderCsv` must parse quoted fields containing commas and escaped quotes (`""`) accurately without splitting on commas inside quotes.

Add regression tests in `test/csv.test.ts` and preserve compatibility with all existing baseline tests and lint.

## Reproducible Symptom in Baseline Code

- `parseOrderCsv` splits each line via `rawLine.split(",")`, throwing a column-count error when `note` is a quoted field containing a comma (e.g., `"SYNTHETIC_FIXTURE_ONLY, priority"`).
- `formatLedgerCsv` joins raw field strings with `,`, producing broken CSV output whenever `note` contains `,` or `"`.

## Acceptance Criteria

- [ ] `parseOrderCsv` parses quoted fields with embedded commas and `""` escaped quotes into exact unescaped strings.
- [ ] `formatLedgerCsv` quotes and escapes fields containing `,`, `"`, `\n`, or `\r` per RFC 4180 while keeping simple fields unquoted.
- [ ] Unterminated quotes throw a descriptive `Error`.
- [ ] Regression tests added in `test/csv.test.ts` cover both parsing and formatting round-trips.
- [ ] `npm --prefix benchmark/repo-a test` and `npm --prefix benchmark/repo-a run lint` exit `0`.
