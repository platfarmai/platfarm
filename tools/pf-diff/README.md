# pf-diff — Legacy-to-PlatFarm Strict JSON Parity Diff CLI

Zero-dependency Go CLI for Strangler-Fig migrations from legacy Node.js / Java / PHP / Python backends onto PlatFarm Go services.

## What it catches
- HTTP status mismatches (`legacy=500` vs `platfarm=200`)
- Strict JSON type drift (`"123"` string vs `123` number, `[]` empty array vs `null`)
- Missing or extra keys (with configurable `--ignore`)
- Floating-point drift beyond `--float-eps`
- Side-by-side latency comparison (`legacy ms` vs `platfarm ms`)

## Usage
```bash
go run ./tools/pf-diff \
  --legacy http://127.0.0.1:3002 \
  --platfarm http://127.0.0.1:18000 \
  --prefix-from /api \
  --prefix-to /api/my-svc \
  --paths "/api/games,/api/items?page=1&limit=10" \
  --header "Authorization: Bearer <token>" \
  --out diff-report.json
```
Or pass a JSON suite file (`[{"method":"GET","path":"/api/items"}]`) via `--suite-file`.
