# DMARC reporter

`dmarc-reporter` polls an IMAP folder for unread messages containing DMARC
aggregate XML reports (plain XML, gzip, or ZIP attachments). Each report is
summarized and sent as a Gotify notification. A message is marked read only
after all its reports have been delivered successfully, so failed deliveries
are retried on the next poll.

## Configuration

| Environment variable | Required | Default | Description |
| --- | --- | --- | --- |
| `IMAP_HOST` | Yes | — | IMAP server hostname |
| `IMAP_PORT` | No | `993` | IMAP TLS port |
| `IMAP_USERNAME` | Yes | — | IMAP login name |
| `IMAP_PASSWORD` | Yes | — | IMAP password |
| `IMAP_FOLDER` | No | `INBOX` | Folder to poll |
| `IMAP_SUCCESS_FOLDER` | No | `DMARC-Processed` | Destination for successfully processed messages |
| `IMAP_FAILURE_FOLDER` | No | `DMARC-Failed` | Destination for messages that could not be processed |
| `MERGE_SOURCE_DOMAINS` | No | — | Comma-separated reverse-DNS domains to summarize together (for example `my.email.server`) |
| `GOTIFY_URL` | Yes | — | Gotify base URL, such as `https://gotify.example.com` |
| `GOTIFY_TOKEN` | Yes | — | Gotify application token |
| `POLL_INTERVAL` | No | `5m` | Poll frequency, as a Go duration (for example `1m`) |
| `GOTIFY_PRIORITY` | No | `5` | Non-negative Gotify message priority |

IMAP connections use TLS. Unread messages without a recognized DMARC report
are marked read without generating a notification. Messages that contain
multiple reports generate one notification per report. Delivery is at-least-once:
if Gotify accepts a report but the IMAP message cannot subsequently be marked
read, that report may be sent again on the next poll.
Successfully processed messages are marked read and moved to
`IMAP_SUCCESS_FOLDER`. Messages that fail parsing or notification delivery are
kept unread and moved to `IMAP_FAILURE_FOLDER`; move them back to `IMAP_FOLDER`
to retry. Both destination folders must already exist on the IMAP server.
Sources whose reverse-DNS hostname matches a configured `MERGE_SOURCE_DOMAINS`
suffix are combined into one summary, including aggregate pass/reject counts and
the contributing IP addresses. Matching is case-insensitive and respects
domain boundaries.

## Docker

```sh
docker build -t dmarc-reporter .
docker run -d --name dmarc-reporter \
  -e IMAP_HOST=imap.example.com \
  -e IMAP_USERNAME=dmarc@example.com \
  -e IMAP_PASSWORD='your-imap-password' \
  -e GOTIFY_URL=https://gotify.example.com \
  -e GOTIFY_TOKEN='your-gotify-token' \
  -e POLL_INTERVAL=5m \
  napnap75/dmarc-reporter:latest
```

In production, pass credentials through your container orchestrator's secret
management rather than storing them in an image or checked-in configuration.

## Run and test from VS Code

Install the Go extension, copy `.env.example` to `.env`, and set the IMAP and
Gotify values in `.env`. In **Run and Debug**, select **Run DMARC reporter** and
start debugging. The `.env` file is gitignored.
