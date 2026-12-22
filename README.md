# Pageup

Pageup turns a local HTML file or small HTML-only directory into an unlisted, shareable URL with one command, and shares any other file the same way:

```console
$ pageup report.html
https://pages.gabrielmalek.com/019c...

$ pageup ./experiment
https://pages.gabrielmalek.com/019d.../

$ pageup file screenshot.png build.log
https://pages.gabrielmalek.com/f/019e.../screenshot.png
https://pages.gabrielmalek.com/f/019e.../build.log
```

Viewing public pages and files requires only the URL, while private pages, sites, and files require an authorized Ed25519 key to download via `pageup get`. Creating, updating, sharing, and managing access require Ed25519-signed requests; the server stores public keys only. Every new upload gets a UUIDv7 URL, existing items can be updated in place by their creator or an admin, and there is no public index.

## Install

macOS or Linux:

```sh
curl -fsSL https://pages.gabrielmalek.com/install.sh | sh
```

Windows PowerShell:

```powershell
irm https://pages.gabrielmalek.com/install.ps1 | iex
```

Every Pageup CLI binary contains the complete `$pages` agent skill. Install it into the detected Codex or `~/.agents` skill directory with:

```sh
pageup skill install
```

Use `pageup skill show` to inspect the embedded instructions, `--harness project` to install under `./.agents/skills`, or `--target DIR` for another agent harness. Existing skill files are preserved unless `--force` is supplied.

The initial machine is configured during deployment. For a new computer, create a separate, revocable key:

```sh
pageup init --endpoint https://pages.gabrielmalek.com --name "Gabriel laptop"
```

The command prints a public key and an approval command. Run that approval command on a computer which already has an admin credential, then verify the new computer:

```sh
pageup doctor
pageup example.html
```

This pairing flow never moves a private key between computers. Use `pageup keys list` and `pageup keys revoke KEY_ID` to audit or revoke devices. New keys default to the upload-only role; pass `--role admin` only when the device should also manage keys.

## Publishing profiles

```sh
pageup --profile personal report.html
pageup --profile whagons doctor
pageup profile default whagons
pageup profile default
pageup profile default auto
```

Put `--profile` before the command or file. The built-in profiles use
`https://pages.gabrielmalek.com` and `https://pageup.whagons.com`, respectively.
Use `pageup --profile personal init` to generate a personal credential, then have a personal Pageup administrator approve its public key. New named credentials go under
`pageup/profiles/` in the platform config directory. A profile can also use an
existing credential in `pageup/config.json` or `pageup-whagons/config.json`
when its saved endpoint matches the profile.

Without a flag, `pageup` uses its legacy config until you save a default.
`pageup-whagons` keeps its own legacy default. Existing `PAGEUP_CONFIG`,
`PAGEUP_ENDPOINT`, and `PAGEUP_PRIVATE_KEY` overrides take precedence over a
saved default. Explicit profiles use their own on-disk credentials.
`pageup profile default auto` restores the legacy selection.

With no profile, saved default, or credential environment overrides, plain
`pageup update`, `pageup get`, `pageup share`, and `pageup delete` can select a
built-in service from a full URL. A bare UUID uses the active credentials. A
full URL must match the selected endpoint before Pageup sends a request.

## CLI

```text
pageup file.html                     upload a file; print its URL
pageup ./site                        upload an HTML-only directory
pageup -                             upload HTML from stdin
pageup --private secret.pdf          upload privately (owner and admins only)
pageup --to alice --to bob file.pdf  share privately with specific authorized keys
pageup --to all report.html          share privately with any authorized server key
pageup --json file.html              return id, URL, and revision state as JSON
pageup --open file.html              upload and open in the default browser
pageup update URL file.html          update HTML without changing the URL
pageup update URL ./site             update or convert to a multi-page site
pageup update UUID -                 update by id with HTML from stdin
pageup photo.png                     share a non-HTML file; print its URL
pageup file a.pdf b.log              share several files, one URL per line
pageup file --private a.pdf b.log    share several files privately
pageup file --name out.log -         share stdin under a file name
pageup update FILE_URL new.pdf       replace a file without changing its URL
pageup update --name v2.pdf URL f    replace and rename a file
pageup get URL [-o PATH]             download a file, page, or site (authenticated)
pageup share URL                     inspect visibility and recipients
pageup share --to alice URL          replace recipients on an existing item
pageup share --add bob URL           add a recipient to an existing item
pageup share --remove bob URL        remove a recipient from an existing item
pageup share --private URL           restrict an existing item to owner only
pageup share --public URL            make a private item public
pageup delete FILE_URL               delete a shared file
pageup doctor                        test connectivity and authentication
pageup whoami                        show the active key
pageup public-key                    print this device's public key
pageup skill show                    print the embedded Pages skill
pageup skill install                 install Pages into an agent harness
pageup keys add --name NAME PUBKEY   authorize another device
pageup keys list                     list authorized devices
pageup keys revoke KEY_ID            revoke a device
```

For a multi-page site, pass a directory containing `index.html` at its root. Pageup recursively preserves up to 100 `.html` files, so links such as `href="about.html"` and `href="docs/"` work as expected. A nested `docs/index.html` is served at the directory-style URL `/docs/`. Directories may contain only HTML: keep CSS and JavaScript inline and use remote URLs for images, fonts, and other assets. The combined uncompressed HTML remains subject to the 5 MiB limit.

## File sharing

Any file that is not HTML can be shared: screenshots, images, PDFs, logs, data exports, archives, and recordings. A single non-HTML path is shared automatically, while `pageup file` accepts several paths or `-` for standard input with `--name`. Files without an extension are published as pages only when their content looks like HTML.

Shared files live at `/f/<uuid>/<name>`. The UUID identifies the file; a missing or outdated name redirects to the current one. Images, PDFs, audio, video, plain text, Markdown, CSV, and JSON are served inline, and every other type, including HTML and SVG, is served as an attachment. `?download` forces an attachment. Responses support Range requests, so media can seek, and they use `Cache-Control: no-cache` with a SHA-256 ETag, so updates appear immediately while unchanged files revalidate cheaply. File responses allow cross-origin reads because they are already public to anyone with the URL.

Updates keep the file name unless `--name` is given. The creator key or an admin can update or delete a file. Uploads stream in both directions: the CLI signs the file's SHA-256 in a header, the server authenticates the request before reading the body, verifies the hash while spooling to a temporary file, and then streams it to storage. Neither side holds the file in memory. Each file is capped by `PAGEUP_MAX_FILE_BYTES` (100 MiB by default). The CLI reports the limit in its 413 error.

Credentials live at `~/.config/pageup/config.json` on Linux, the normal application config directory on macOS/Windows, and always use mode `0600` where supported. `PAGEUP_CONFIG` selects another config file. Headless agents can use `PAGEUP_PRIVATE_KEY` with `PAGEUP_ENDPOINT` instead; treat the private-key value as a secret.

## Private sharing

Any hosted file, HTML page, or HTML site can be uploaded privately by passing `--private` or `--to`:

```sh
pageup --private notes.pdf
pageup --to "Alice laptop" report.html
pageup --to a1b2c3d4e5f60708 --to bob ./private-site
pageup --to all team-brief.md
pageup file --to alice build.log artifact.zip
```

- `--private` restricts access to the creator key and server admins.
- `--to <key-id-or-name>` implies `--private` and grants read access to the named authorized key(s). Pass `--to` multiple times or comma-separated. Recipients can be specified by key ID or unique key name; the server resolves names against its authorized key store.
- `--to all` grants read access to any currently authorized key on the server.

Private items are completely blocked on the public `/f/<id>/<name>` and `/<id>` URLs (they return `404 Not Found` without redirecting or leaking filenames). Authorized recipients download them with signed requests using `pageup get`:

```sh
pageup get https://pages.gabrielmalek.com/f/019e.../notes.pdf
pageup get -o ./out.pdf https://pages.gabrielmalek.com/f/019e.../notes.pdf
pageup get --stdout https://pages.gabrielmalek.com/019d...
pageup get -o ./site-dir https://pages.gabrielmalek.com/019c.../
```

`pageup get` verifies file SHA-256 digests on download, writes private files with mode `0600` (and private site directories with mode `0700`), refuses to overwrite existing files unless `--force` is passed, and unpacks multi-page HTML sites into a directory (or saves the raw archive when `-o` ends in `.zip`).

Creators and admins can inspect or update access on existing files, pages, and sites without re-uploading content using `pageup share` (or alongside content updates with `pageup update --private|--public|--to`):

```sh
pageup share URL
pageup share --add "Bob desktop" URL
pageup share --remove "Bob desktop" URL
pageup share --to all URL
pageup share --private URL
pageup share --public URL
```

Revoking a device key (`pageup keys revoke KEY_ID`) immediately revokes its ability to download any private items shared with it. Private uploads use dedicated `/api/private/` endpoints so an older server fails closed (`405`) instead of publishing private content publicly.

## Security model

Each request signs the HTTP method, path, Unix timestamp, random UUIDv7 nonce, SHA-256 body hash, and (when present) the `X-Pageup-Access` header. The server rejects unknown keys, modified requests, timestamps outside five minutes, and replayed nonces. Admin-only endpoints add, list, or revoke keys. Upload-only keys cannot manage access.

Pages and sites are capped at 5 MiB of HTML. Sites are additionally capped at 100 HTML files; archives are validated against path traversal, duplicate paths, non-HTML entries, and expanded-size abuse before storage. Content is stored outside the container on a persistent volume and served as uncached `text/html` so in-place updates appear immediately. Each page and file records its creator key: that key and admin keys may update it or change its access policy at the same UUID. Legacy pages without ownership metadata are admin-only until an admin updates them once. Public pages and files can be viewed by anyone with the URL (UUID randomness and the absence of a listing provide link privacy, not access control); private pages and files return `404` on public URLs and require an authorized key on `/api/files/<id>` or `/api/pages/<id>`.

## Development

The project uses only the Go standard library.

```sh
make check
make build
make docker
```

The container builds CLI downloads for Linux, macOS, and Windows on amd64 and arm64. `scripts/render-coolify-dockerfile.sh` produces the self-contained Dockerfile used by the no-Git Coolify deployment.

Server settings:

| Variable | Default | Purpose |
| --- | --- | --- |
| `PAGEUP_PUBLIC_URL` | derived from request | Canonical origin returned after upload |
| `PAGEUP_DATA_DIR` | `/data` | Persistent pages, files, and authorized-key store |
| `PAGEUP_DOWNLOADS_DIR` | `/app/downloads` | Cross-platform CLI binaries |
| `PAGEUP_BOOTSTRAP_KEYS` | required on first boot | JSON array containing at least one admin public key |
| `PAGEUP_MAX_PAGE_BYTES` | `5242880` | Maximum HTML bytes per page or site |
| `PAGEUP_MAX_FILE_BYTES` | `104857600` | Maximum bytes per shared file |
| `PAGEUP_LISTEN_ADDR` | `:8080` | HTTP listen address |
