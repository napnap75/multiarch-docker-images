# Archivist

Archivist automatically classifies and files your PDF documents. It watches the `inbox/` prefix of a self-hosted S3 bucket, identifies each document from the text of its pages (emitting company, type, date, business fields), then moves it — renamed according to a configurable template — into an organized prefix structure. Documents that cannot be classified with certainty go to `pending/` for review in a local web dashboard.

The application is 100% offline: no cloud APIs, no data ever leaves your server.

## How it works

1. A PDF is dropped into `inbox/` (via Nextcloud or any S3 client).
2. Archivist extracts the text page by page, applies the classification rules, and computes the new file name.
3. Valid result: the file is moved to `files/`, under the path produced by its naming template. Status `processed`.
4. Invalid result (missing mandatory field, failing rule, unknown template): the file goes to `pending/`, along with the recognized fields and the errors. Status `pending`.
5. From the dashboard, you correct the fields of a `pending` file: it is re-filed and takes the status `validated`. You can also directly validate a `processed` file.

Duplicates (same sha256) are ignored: the `inbox/` copy is deleted, the original stays in place — no data is lost, the content is identical.

Files in `inbox/` that are not PDFs (no `%PDF-` header) are left as-is: they are never imported and stay in place until you remove or rename them.

## Prerequisites

- An S3 bucket, with three prefixes: `inbox/`, `pending/`, `files/` (configurable through `ARCHIVIST_S3_INBOX_PREFIX`, `ARCHIVIST_S3_PENDING_PREFIX` and `ARCHIVIST_S3_FILES_PREFIX`; set `ARCHIVIST_S3_FILES_PREFIX=/` to file documents at the bucket root). Versioning is not required, but it is strongly recommended: without it, a file deleted by the application or by a bug is lost for good; with it, deleted objects stay recoverable via delete markers. The application logs a warning at startup when versioning is disabled (visible in the admin dashboard, Dashboard > Logs).
- An S3 user with read/write access to the bucket.
- Docker.

## Installation

```bash
docker run -d --name archivist \
  --restart unless-stopped \
  -p 8090:8090 \
  -v archivist-data:/app/pb_data \
  -v /path/to/archivist-config:/app/config:rw \
  -e ARCHIVIST_S3_ENDPOINT="s3.mydomain.fr:9000" \
  -e ARCHIVIST_S3_ACCESS_KEY="..." \
  -e ARCHIVIST_S3_SECRET_KEY="..." \
  -e ARCHIVIST_S3_BUCKET="documents" \
  -e ARCHIVIST_S3_USE_SSL="true" \
  -e ARCHIVIST_ADMIN_EMAIL="me@mydomain.fr" \
  -e ARCHIVIST_ADMIN_PASSWORD="..." \
  napnap75/archivist:latest serve --config /app/config/config.jsonc
```

The dashboard is available at `http://<server>:8090/`, the PocketBase admin at `http://<server>:8090/_/`.

## Building the image

```bash
docker build -t napnap75/archivist:latest archivist/
```

The build has two stages: the builder compiles a static binary (CGO disabled), and the runtime image is `scratch` containing only that binary, the CA bundle (the S3 endpoint is HTTPS by default), the timezone database, and the writable data directories. The container runs as the non-root user 65532: a named volume for `/app/pb_data` works out of the box; for host bind mounts, make the directories writable by UID 65532 (`chown 65532:65532` the directories first). The image has no shell, so `docker exec` is not available.

## Configuration

Two distinct configurations:

- Technical (infrastructure): container environment variables. Holds the S3 server address, credentials, bucket name, admin account.
- Functional (business): the `config.jsonc` file, mounted in a writable configuration directory. It holds the fields to extract, the classification rules, and the naming templates; the dashboard editor can save and activate it.

The functional configuration is loaded at startup. Saving a valid draft from the dashboard writes the file and activates it immediately; manual edits made outside the dashboard require a container restart.

### Environment variables

| Variable | Required | Description |
|---|---|---|
| `ARCHIVIST_S3_ENDPOINT` | yes | S3 server address (host:port) |
| `ARCHIVIST_S3_ACCESS_KEY` | yes | S3 access key |
| `ARCHIVIST_S3_SECRET_KEY` | yes | S3 secret |
| `ARCHIVIST_S3_BUCKET` | yes | Bucket name |
| `ARCHIVIST_S3_USE_SSL` | no | `true` (default) for HTTPS, `false` for HTTP |
| `ARCHIVIST_S3_REGION` | no | S3 region used for request signatures, default `garage` |
| `ARCHIVIST_S3_INBOX_PREFIX` | no | Bucket prefix polled for new PDFs, default `inbox` |
| `ARCHIVIST_S3_PENDING_PREFIX` | no | Bucket prefix for the review queue, default `pending` |
| `ARCHIVIST_S3_FILES_PREFIX` | no | Bucket prefix documents are filed under, default `files`; set `/` to file them at the bucket root |
| `ARCHIVIST_POLL_INTERVAL` | no | Cron expression for polling `inbox/`, default `* * * * *` (every minute) |
| `ARCHIVIST_ADMIN_EMAIL` | yes | Admin account (dashboard and PocketBase) |
| `ARCHIVIST_ADMIN_PASSWORD` | yes | Admin account password |
| `ARCHIVIST_HTTP_ADDR` | no | Listen address, default `0.0.0.0:8090` |

The PocketBase command is `serve` (the Docker image uses it by default). To load a different functional config file, pass `--config /path/to/config.jsonc` after `serve`. This overrides `ARCHIVIST_CONFIG`, which defaults to `config.jsonc`. The directory containing the active file must be writable by the container user (UID 65532) for dashboard save-and-activate; the editor validates the draft before replacing the file.

The `pb_data` volume holds the PocketBase SQLite database (documents, history, full-text search index): it must persist across restarts.

### The config.jsonc file

Three sections:

- `fields`: fields to extract, with a technical `name`, a required French display title (`french`), a type (`text`, `number`, `date`, `boolean`, `enum`) and whether they are mandatory. An unidentified mandatory field sends the document to `pending/`.
- `rules`: an ordered tree of rules. Each rule activates if its `when` expression is true, then assigns fields (`set`), removes some (`delete`), and evaluates its child rules.
- `templates`: naming templates. A template produces the full path under `files/`, with `{...}` expressions evaluated in the document context.

A commented `config.jsonc` example file is provided in the repository. The configuration editor presents `fields` and `templates` as tables and `rules` as collapsible, editable sections, each with a rename pencil, a magnifier opening an impacted-files popup — choose one of the section's `when` conditions in the upper part, the documents matching it (hierarchy of parents included) are listed with their status in the lower part — and a trash. It can test a draft against pasted page JSON or a document's stored pages; the preview includes proposed fields, errors, rendered path and rule trace. Changes are activated only after an explicit save and full validation. Invalid drafts leave the active file and configuration unchanged.

### Minimal example

```jsonc
{
  "fields": [
    { "name": "emittingCompany", "french": "Société émettrice", "type": "text", "mandatory": true },
    { "name": "documentType",    "french": "Type de document",   "type": "enum", "mandatory": true },
    { "name": "emissionDate",    "french": "Date d'émission",    "type": "date", "mandatory": true },
    { "name": "template",        "french": "Modèle de nommage",  "type": "enum", "mandatory": false }
  ],
  "rules": [
    {
      "when": "pages[0] contains `BRED`",
      "set": [
        { "field": "emittingCompany", "value": "BRED" },
      ]
    },
    {
      "when": "pages[0] contains `Relevé de compte`",
      "set": [
        { "field": "documentType", "value": "Relevé de compte" },
        { "field": "template",     "value": "bank_statement" }
      ]
    }
  ],
  "templates": {
    "bank_statement": "{emittingCompany}/{emissionDate.Format(`2006-01-02`)}_{documentType}.pdf",
    "default":        "Divers/{documentType}.pdf"
  }
}
```

## Dashboard

- Document list with status, filters, and combined search: full text (content of all pages) and fields.
- Detail view with PDF preview (streamed from S3) and extracted fields. Debug mode shows the detail of every rule evaluation.
- Correction: a form to edit the fields. A draft save is always possible: it persists the values with no side effect (no template evaluation, no re-filing, no status change). Only the full correction — re-filing and validation — is refused while the rendered name still has errors. A corrected file is re-filed and becomes `validated`; a corrected `pending` file leaves the review queue. A pending file can also be re-run against the current rules from the document list; if classification succeeds, it is filed and becomes `processed`.
- Validation: direct transition from `processed` to `validated`, and back to `processed`; both bulk-editable from the document list.
- History: every document has a complete, timestamped trace (import, correction, validation) readable from its detail view.
- Tools: maintenance tasks run by hand (see Tools below).
- Configuration editor: edit fields, rules and templates, test against pasted or stored page text, and save a validated configuration without restarting the container.

## Tools

The `Outils` page of the dashboard runs maintenance tasks by hand: one card per tool with its description, a run button, a live progress bar while the task runs (cancellable), and a summary with per-outcome counts when it ends. One task at a time.

Each tool also has a `Simulation` button. A simulation performs every check of the tool but writes nothing: no move, no record update, no event. It reports what would happen through the same counts — and, for the re-filing, the list of the planned moves with a mention when a target key is already occupied and a conflict suffix would be applied.

The first tool, `Recherche des fichiers perdus`, reconciles the bucket with the database when files have been moved by hand (e.g. through Nextcloud). It scans only `.pdf` objects (case-insensitive extension) under the pending and files prefixes — the whole bucket when `ARCHIVIST_S3_FILES_PREFIX=/` — computes each object's sha256 and compares it against the database; objects in the inbox prefix and other file types are ignored:

- the object is at the key its record knows: nothing happens;
- the object was moved outside the application: the record's `file_key` is corrected to the new key and a `relocated` event is appended to the document's history (the object itself never moves);
- the object is unknown of the database: it is moved to the inbox prefix to be processed automatically by the poller;
- a record whose file has disappeared from the bucket is only reported in the summary, never acted upon.

In simulation mode the same outcomes are computed and counted, but nothing moves and nothing is updated.

The second tool, `Re-filer tous les documents`, applies a change of `ARCHIVIST_S3_FILES_PREFIX` or of a naming template to the documents already filed. It re-computes the target key of every `processed` or `validated` document from its stored fields and the active templates (documents `pending` are never touched), then moves the objects that are no longer where their name says (conflict suffix on collision, `relocated` event and `file_key` update in the document's history):

- the computed target equals the current key: nothing happens;
- the document's stored template no longer exists or renders no key: the document is left in place and reported in the summary, never counted as an error;
- a per-document failure is logged and reported, and the task continues with the next document.

In simulation mode the tool does all of the above without writing anything, and lists the planned moves (old key → new key, with a collision mention when the target key exists already).

## Nextcloud integration

Mount the S3 bucket as Nextcloud external storage. Users drop files into `inbox/`, browse and share from `files/`. Archivist and Nextcloud work on the same objects; neither is the exclusive interface of the other.

## Logs

- Startup errors (missing environment variable, invalid `config.jsonc`) are written to the container's stderr: read them with `docker logs archivist`.
- Runtime activity — imports, duplicates, recoveries, and the rule-evaluation trace at Debug level — is logged through PocketBase's logger and browsable from the admin dashboard: Dashboard > Logs, filterable by level and message. Retention and the minimum log level are configured from the standard PocketBase logs settings.

## E2E tests

A single-file end-to-end suite runs a built image against a disposable Garage container and follows documents through the whole pipeline (import, duplicate, pending, correction, validation, append-only, recovery, restart, maintenance tools with their simulation mode, custom S3 prefixes with files at the bucket root):

```
cd archivist
E2E_IMAGE=archivist:e2e go test ./e2e -v -count=1
```

Build the image first: `docker build -t archivist:e2e .` (see Building the image).

Without `E2E_IMAGE` the suite skips. The suite drives the poller through the superuser-only `POST /api/archivist/poll` route instead of waiting for the cron. `E2E_KEEP=1` leaves the containers running after the run for debugging; `GARAGE_IMAGE` overrides the Garage image (default `dxflrs/garage:v2.5.0`). See arch.md section 10.

## Troubleshooting

- A file stays in `inbox/`: check the logs — admin dashboard, Dashboard > Logs (`docker logs archivist` shows startup errors). Frequent causes: the file is not a PDF (left in place by design), unreadable PDF (goes to `pending/`), transient S3 error (retried on the next pass).
- A file goes to `pending/`: open its detail view in the dashboard; the classification error(s) are displayed there.
- The container does not start: invalid `config.jsonc`. The full error message is in the container logs; the application refuses to start with a partially valid configuration.
- After editing the mounted `config.jsonc` outside the dashboard: `docker restart archivist`. Dashboard edits take effect after a successful save and activate; invalid drafts do not replace the active configuration.
