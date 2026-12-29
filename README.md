# convert-backend

Converts files between video, audio, image, document and archive formats, using ffmpeg, ImageMagick,
librsvg, LibreOffice, pandoc, poppler and libarchive. Self-hosted, no size limit.

- **Uploads** arrive in chunks and resume after a broken connection.
- **Conversions** wait in a queue: two slots for video, three for everything else.
- **Files** are deleted 24 hours after their last conversion. New uploads are refused before the disk runs full.
- **Contract:** [openapi.yaml](internal/api/openapi.yaml)

## Security

There is no login here. The service trusts the `X-authentik-username` header, so only a proxy that
overwrites it may reach the port. Each tool runs under [Landlock](https://landlock.io) and sees the
system, its one source file and its own work directory. The pod has no way out to the network.

## Development

    CONVERT_DEV_USER=me CONVERT_MIN_FREE_GB=5 go run ./cmd/convert
    go test ./...
    docker build --target test .   # every pair of formats, with the tools that ship

| Variable | Default | |
|---|---|---|
| `CONVERT_DATA_DIR` | `data` | database, uploads and results |
| `CONVERT_MIN_FREE_GB` | `100` | stays free on the disk |
| `CONVERT_RETENTION_HOURS` | `24` | |
| `CONVERT_HEAVY_SLOTS`, `CONVERT_LIGHT_SLOTS` | `2`, `3` | conversions at the same time |
| `CONVERT_DEV_USER` | | signs everybody in, never set it on a server |
