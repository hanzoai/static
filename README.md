<p align="center"><img src=".github/hero.svg" alt="static" width="880"></p>

# Hanzo Static

Static file server for Hanzo sites and SPAs — runs either as a standalone
`FROM scratch` binary (`cmd/static`) or as a middleware plugin in Hanzo Ingress.

Canonical repository: `git.hanzo.ai/hanzoai/static` (Go module `github.com/hanzoai/static`).

## Quickstart

Zero required flags or environment variables:

```bash
make build
./static
```

Serves `.` locally (or `/public` inside a container image) on `:3000`, with a
liveness probe at `/healthz`.

## Standalone flags and environment

| Flag | Env | Default | Purpose |
|---|---|---|---|
| `-port` | — | `3000` | Listen port |
| `-root` | `STATIC_ROOT` | `/public` if present, else `.` | Root directory to serve |
| `-spa` | — | `false` | Fallback non-asset 404s to `index.html` |
| `-404` | — | `""` | Custom 404 page relative to root (served with HTTP 404) |
| `-key` | `HANZO_KEY` | `""` | Site publishable key (`pk-…`) for Hanzo tag injection |
| `-s3-bucket` | `S3_BUCKET` | `""` | Serve from S3 instead of local filesystem |
| `-s3-endpoint` | `S3_ENDPOINT` | `""` | S3 endpoint URL (`AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY`) |
| `-s3-region` | `S3_REGION` | `us-east-1` | S3 region |
| `-s3-prefix` | `S3_PREFIX` | `""` | S3 key prefix (`S3_USE_SSL=true` for HTTPS) |

Security header overrides: `HANZO_STATIC_CSP`, `HANZO_STATIC_PERMISSIONS_POLICY`.

## Runtime config (`SPA_*`)

On startup (local filesystem mode), any `SPA_*` environment variable templates
`<root>/config.json` before listening (`SPA_API_HOST` → `apiHost`, digits →
number, `true`/`false` → bool, `"v": 1`). When no `SPA_*` vars are set, any
existing `config.json` is left untouched.

## Behavior

- **Clean URLs:** `/docs/page` resolves `docs/page.html` or `docs/page/index.html` in place without redirecting; directories never shadow a sibling `.html` file.
- **Caching:** Content-hashed paths (`/_next/static/`, `/_nuxt/`, `/_astro/`) get `public, max-age=31536000, immutable`; HTML documents default to `no-cache`; other assets default to `max-age=86400`.
- **Compression:** Standalone binary gzips compressible responses ≥ 1 KB when the client accepts gzip (skips already-compressed types, `Range`, and `HEAD`, sets `Vary: Accept-Encoding`).
- **Hanzo tag:** When `-key` / `HANZO_KEY` (`pk-…`) is set, injects `<script defer src="https://api.hanzo.ai/v1/event.js" data-key="…"></script>` before `</head>` in HTML responses under 1 MB and admits `https://api.hanzo.ai` in existing CSP `script-src`/`connect-src`.

## Ingress middleware plugin

```yaml
experimental:
  localPlugins:
    static:
      moduleName: github.com/hanzoai/static
```

```yaml
http:
  middlewares:
    site:
      plugin:
        static:
          root: /var/www/html
          spaMode: true
          spaIndex: index.html
          key: pk-...
          cacheControl:
            ".html": "no-cache"
            ".js": "max-age=31536000"
            ".css": "max-age=31536000"
            "*": "max-age=86400"
```

## Development

```bash
make build    # CGO_ENABLED=0 static binary (./static)
make vet      # CGO_ENABLED=0 go vet ./...
make test     # CGO_ENABLED=0 go test -v -cover ./...
make lint     # golangci-lint run
make clean    # remove ./static and ./vendor
```

CI runs `CGO_ENABLED=0 go build ./...`, `go vet ./...`, and `go test -cover ./...`
(see `hanzo.yml`) and builds `ghcr.io/hanzoai/static` for `linux/amd64` and `linux/arm64`.

## License

Apache 2.0 — see [LICENSE](LICENSE) and [NOTICE](NOTICE).
