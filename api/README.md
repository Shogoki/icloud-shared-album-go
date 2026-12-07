# iCloud Shared Album Go REST API

A REST API server built in Go that provides easy access to iCloud Shared Albums. This API mirrors the functionality of the Deno TypeScript API and provides a simple HTTP interface for fetching shared album photos.

## Features

- ✅ **Album endpoint** returning a shared album's photos as JSON
- ✅ **Image proxy** with stable, non-expiring URLs a static site can embed
- ✅ **Album caching** so a page of images costs one iCloud lookup, not one per image
- ✅ **CORS** for web application integration, loopback always allowed for local development
- ✅ **Chronological ordering** by date created
- ✅ **Docker support** with multi-stage builds

## Quick Start

### Local Development

```bash
# Run the API server locally
go run main.go

# Or use the Makefile
make start
make dev
```

The API will be available at `http://localhost:8000`

### Docker

```bash
# Build the Docker image
make docker-build

# Run with Docker
make docker-run

# Or with docker-compose
docker-compose up --build
```

## API Endpoints

### GET /album/:key

Fetches photos from an iCloud shared album.

**Parameters:**
- `key` (path parameter): The album token from the iCloud shared album URL — the part after `#` in `www.icloud.com/sharedalbum/#…` links, or the last path segment of `photos.icloud.com/shared/album/…` links

**Response:**
```json
[
  {
    "photoGuid": "CF778672-3802-48BD-BE8C-9314656F065C",
    "caption": "Photo caption",
    "fullImageUrl": "https://cvws.icloud-content.com/.../full-image.JPG",
    "thumbnailUrl": "https://cvws.icloud-content.com/.../thumbnail.JPG",
    "assetType": "image",
    "width": 2049,
    "height": 1536,
    "thumbWidth": 342,
    "thumbHeight": 257,
    "smallWidth": 640,
    "smallHeight": 480,
    "mediumWidth": 1024,
    "mediumHeight": 768
  }
]
```

> **`fullImageUrl` and `thumbnailUrl` expire.** They are signed by iCloud and
> stop working twenty minutes after iCloud issues them — so within minutes of
> the response — and cannot be baked into a static page. Use `photoGuid` with
> the image proxy below for anything that outlives that window.

Responses carry `Cache-Control: public, max-age=900`, shortened so that no
cached copy outlives its URLs: whenever it is used, every URL in it still has at
least five minutes left. Errors carry `Cache-Control: no-store` (see
[Error Handling](#error-handling)).

**Status Codes:**
- `200 OK`: Photos found and returned
- `400 Bad Request`: Missing or invalid album key
- `500 Internal Server Error`: The album could not be resolved — including when
  iCloud returns no photos at all, which is far more often a failed lookup than
  an emptied album

**Example:**
```bash
curl "http://localhost:8000/album/B19Gtec4X8nCmDH"
```

### GET /img/:album/:photoGuid/:size

Streams one image, optionally suffixed `.jpg`. `size` is one of:

| size | what | typical |
|---|---|---|
| `thumb` | iCloud's preview, as stored | 342px (360×480 for `photos.icloud.com` albums), 30–125 KB |
| `small` | the original scaled so its longer edge is at most 640px, JPEG q80 | 25–110 KB |
| `medium` | the original scaled so its longer edge is at most 1024px, JPEG q80 | 60–260 KB |
| `full` | the original, as stored | 2048px, 0.3–1.3 MB |

`small` and `medium` exist because neither stored derivative fits most of what
a page shows: the preview is blurry on a retina screen, and the original is
several times more bytes than the screen can use. `small` is sized for a
gallery tile on a 2x screen, `medium` for cards, headers and link previews.
They are resized on request
(never enlarged — an original already within 1024px is streamed as-is), at
most four at a time, and cached like the other sizes. If the original cannot
be decoded as an image — a video, say — the preview is served instead, so an
`<img>` asking for a resized size always gets a picture. `Range` is not
supported for the resized sizes.

**Use the `.jpg` form.** A CDN's default cache level typically decides what is
cacheable from the file extension in the path; without one these look like
dynamic responses and are never cached. The suffix is cosmetic — the bytes are
whatever iCloud stored.

Unlike the signed URLs above, **this URL never expires** — which is what makes
it usable from static markup generated ahead of time:

```html
<img src="https://api.example.com/img/B2R5.../CF778672-.../thumb"
     width="342" height="257" loading="lazy" alt="…">
```

The proxy resolves the current signed URL server-side and streams the bytes
back. It can only ever fetch URLs iCloud itself returned for the requested
album, so it is not a general-purpose fetcher.

Responses carry `Cache-Control: public, max-age=2592000` and an `ETag` taken
from the derivative checksum, so a matching `If-None-Match` is answered with a
`304` without touching iCloud. `Range` is forwarded upstream so seeking within
a video works.

Because a success is cached for a month, the proxy is careful about what it
lets look like one, and about what it calls permanent:

- **A `2xx` is always a whole image.** An upstream answer that is not
  `image/*` or `video/*` is a `502`. If iCloud drops the connection mid-image,
  the response is cut off rather than ended cleanly, so no cache can store the
  truncated bytes as complete.
- **`404` means a fresh listing lacks the photo.** A photo missing from the
  cached album — or missing its signed URL — sends the proxy back to iCloud for
  a new listing first, at most once a minute per album. If that lookup fails,
  the answer is a `502`: nobody knows whether the photo exists.
- **Momentary failures are retried once**: an album lookup that fails or comes
  back empty, and an asset fetch that fails outright or gets a `5xx`.
- **Errors are never cached** (`Cache-Control: no-store`).

This route is deliberately **not** wrapped in the CORS middleware. Images are
loaded as `<img src>`, which is not subject to CORS, and the middleware stamps
`Vary: Origin` on whatever it wraps — which stops a CDN caching the response at
all, since caches refuse to store anything that varies on a header other than
`Accept-Encoding`. Keep it off this route.

**Status Codes:**
- `200 OK` / `206 Partial Content`: image streamed
- `304 Not Modified`: the client's `ETag` still matches
- `400 Bad Request`: `size` is not `thumb`, `small`, `medium` or `full`
- `404 Not Found`: a fresh listing of the album has no such photo, or the photo
  has no derivative at all
- `502 Bad Gateway`: the album or the image could not be fetched from iCloud,
  iCloud returned no URL for it, or what it returned was not an image

```bash
curl "http://localhost:8000/img/B19Gtec4X8nCmDH/<photoGuid>/thumb.jpg" -o photo.jpg
```

Verify caching is actually working after a deploy — `DYNAMIC` here means every
view is re-fetched from iCloud:

```bash
curl -sI "https://your-api/img/<album>/<photoGuid>/full.jpg" | grep -i 'cf-cache-status\|vary'
```

### GET /health

Liveness probe used by the container healthcheck. Always returns `200` with
`{"status":"ok"}` and never calls iCloud, so an upstream outage does not mark
the container unhealthy.

```bash
curl "http://localhost:8000/health"
```

## Configuration

### Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | `8000` | Port number for the API server |
| `CORS_ALLOWED_ORIGINS` | *(none)* | Comma-separated list of browser origins allowed to call the API. Loopback origins are always allowed on top of these. |
| `ALBUM_CACHE_TTL_SECONDS` | `900` | The longest a resolved album is reused. An album is re-fetched sooner, five minutes before its first signed URL expires, whatever this says. |

See `.env.example` for a template.

### CORS Configuration

Allowed origins come from `CORS_ALLOWED_ORIGINS` at runtime rather than being
compiled in, because this repository — and the container image built from it —
are public. The production origins live only in the Dokploy application's
environment.

```bash
CORS_ALLOWED_ORIGINS=https://example.com,https://dev.example.com
```

Loopback origins (`http://localhost:*`, `http://127.0.0.1:*`, `http://[::1]:*`)
are **always** allowed, on top of whatever is configured. Without that, setting
`CORS_ALLOWED_ORIGINS` to the production site silently breaks every local
`hugo server`, and the only symptom is a `Failed to fetch` in the browser
console. Nothing here is protected by the origin check — the albums are public
and the API is read-only — so it governs only which sites may spend this
server's bandwidth.

Any non-loopback origin that is not configured is rejected.

## Response Format

The API returns a simplified format compared to the full iCloud API response:

- **`photoGuid`**: Stable identifier; addresses the image proxy
- **`caption`**: Photo caption/description
- **`fullImageUrl`**: Signed URL to the full-size image — **expires within minutes**
- **`thumbnailUrl`**: Signed URL to the thumbnail — **expires within minutes**
- **`assetType`**: Either "image" or "video"
- **`width`** / **`height`**: Full-size dimensions
- **`thumbWidth`** / **`thumbHeight`**: Thumbnail dimensions
- **`smallWidth`** / **`smallHeight`**, **`mediumWidth`** / **`mediumHeight`**: Dimensions of the proxy's resized sizes

Photos are sorted by date created, ascending, with a `photoGuid` tiebreak so
photos sharing a timestamp keep a stable order between calls — a generator that
commits this order to markup would otherwise see spurious diffs.

iCloud ships two derivatives per photo — a preview and a ~2048px rendition.
Legacy albums key them by size (`342`, `2048`); `photos.icloud.com/shared/album`
albums key them by resource name (`JPEGThumb`, `JPEGMed`, sometimes a JPEG
`Original`, and video renditions for videos). Neither set is guaranteed, so the
thumbnail and full image are chosen as the smallest and largest by file size.

## Development

### Build Commands

```bash
# Local development
make start          # Run the server
make dev           # Run in development mode

# Building
make build         # Build binary
make clean         # Clean up binary

# Docker
make docker-build  # Build Docker image
make docker-run    # Run Docker container
```

### Project Structure

```
api/
├── main.go              # Wiring: config, router, CORS, health
├── album.go             # /album/{key} and the photo → JSON mapping
├── image.go             # /img/{album}/{guid}/{size} proxy
├── resized.go           # the resized "small" and "medium" sizes
├── cache.go             # Album cache shared by both endpoints
├── go.mod              # Go module dependencies
├── Makefile           # Build and development commands
├── Dockerfile         # Docker image configuration
├── docker-compose.yml # Local development only (production runs on Dokploy)
├── .env.example       # Template for local environment variables
├── .dockerignore      # Docker build exclusions
└── README.md          # This file
```

### Dependencies

- **Gorilla Mux**: HTTP router for RESTful routes
- **rs/cors**: CORS middleware for cross-origin requests
- **icloud-shared-album-go**: Core library for iCloud album access

## Deployment

Deployment is continuous: pushing to `main` builds the image, publishes it to
GHCR and asks Dokploy to redeploy. See `.github/workflows/deploy.yml`.

```
push to main ──▶ go vet / go test ──▶ build image ──▶ ghcr.io ──▶ Dokploy pulls
```

Images are published as `ghcr.io/shogoki/icloud-shared-album-go-api`, tagged
`latest` (what Dokploy pulls) plus immutable `sha-<commit>` and semver tags for
rollbacks. Tagging a release `v*` runs the same pipeline and adds version tags.

### Configuration split

This repository is public, so nothing environment-specific is committed:

| Value | Lives in |
|---|---|
| `DOKPLOY_URL`, `DOKPLOY_API_KEY`, `DOKPLOY_APP_ID` | GitHub Actions secrets |
| API domain | Dokploy application domain |
| `CORS_ALLOWED_ORIGINS`, `PORT` | Dokploy application environment |

The domain and origins are needed only at runtime, never at build time, so they
appear in neither the workflow logs nor the published image.

Until the three secrets are set the deploy step skips with a message and the
image build still runs.

### Docker Production

The Dockerfile uses a multi-stage build; the build context is this directory.

1. **Builder stage**: Downloads dependencies and compiles a static Go binary
2. **Runtime stage**: Minimal Alpine image with the binary, CA certificates and
   a non-root user

```bash
docker build -t icloud-api-go:dev .
docker run --rm -p 8000:80 -e PORT=80 icloud-api-go:dev
```

The image declares a `HEALTHCHECK` against `/health`.

### Docker Compose

`docker-compose.yml` is for local development only — production runs on Dokploy,
which pulls the published image directly.

```bash
cp .env.example .env
docker-compose up --build
```

## Error Handling

The API provides proper HTTP status codes and JSON error responses:

```json
{
  "error": "Failed to fetch album",
  "message": "Detailed error description"
}
```

Every error response carries `Cache-Control: no-store` and no `ETag`. An error
describes one moment — iCloud was slow, an album came back half resolved — and
a cache that keeps it turns a blip into a broken image for hours. Leaving the
header off is not enough: a CDN fills in its own default, and Cloudflare's is
`max-age=14400`.

Check after a deploy:

```bash
curl -sI "https://your-api/img/<album>/00000000-0000-0000-0000-000000000000/medium.jpg" | grep -i 'HTTP/\|cache-control'
# HTTP/2 404 … cache-control: no-store
```

## Security

- **CORS**: Configured for specific allowed origins, plus loopback — applied to
  `/album` only, since `/img` is not subject to CORS
- **No sensitive data exposure**: Only returns processed photo URLs and metadata
- **Minimal attack surface**: Stateless API with no data persistence
- **Proxy is not an open fetcher**: `/img` can only reach URLs iCloud returned
  for the requested album; it never takes a URL from the caller
- **Signed URLs stay out of errors and logs**: upstream failures report a
  generic message rather than echoing the URL

## Troubleshooting

### Common Issues

1. **Port already in use**: Change the `PORT` environment variable
2. **CORS errors**: Add your domain to `CORS_ALLOWED_ORIGINS` in the deployment's environment. Local development needs no configuration — loopback is always allowed.
3. **Album not found**: Verify the album token is correct and the album is accessible

### Logging

The API logs startup, CORS configuration and errors. The library's verbose
protocol trace is **off**: it prints every signed asset URL, and those do not
belong in a production log. Turn it on while debugging by setting `Logf` on the
client in `main.go`:

```go
client := icloudalbum.NewClient()
client.Logf = log.Printf
```

## License

This project uses the same license as the parent icloud-shared-album-go module.
