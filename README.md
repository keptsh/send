# kept/send

Email campaigns you can host: contacts, tag segments, `{{var}}` templates, rate-limited SMTP sending, a send log and one-click unsubscribe.

**Replaces: Amazon Pinpoint email (retired Oct 30, 2026)**

Part of [kept](https://github.com/keptsh) — open source that doesn't get shut down.

## Quick start

Docker:

```sh
docker build -t kept-send .
docker run -p 8087:8087 -v kept-send:/data \
  -e KEPT_API_KEY=change-me \
  -e KEPT_SMTP_HOST=smtp.example.com -e KEPT_SMTP_USER=apikey -e KEPT_SMTP_PASS=secret \
  -e KEPT_SMTP_FROM='News <news@example.com>' \
  -e KEPT_PUBLIC_URL=https://send.example.com \
  kept-send
```

Go (1.22+):

```sh
KEPT_API_KEY=change-me KEPT_SMTP_HOST=localhost KEPT_SMTP_PORT=1025 KEPT_SMTP_FROM=me@example.com go run .
```

Send a campaign:

```sh
H='Authorization: Bearer change-me'
curl -s -H "$H" localhost:8087/contacts -d '{"email":"ada@example.com","name":"Ada","tags":["news"],"attributes":{"city":"Hobart"}}'
curl -s -H "$H" localhost:8087/segments -d '{"name":"Newsletter","tags":["news"]}'          # => {"id":"SEG",…}
curl -s -H "$H" localhost:8087/templates -d '{"name":"Dec","subject":"News for {{name}}",
  "text":"Hi {{name}} in {{city}}.\nUnsubscribe: {{unsubscribe_url}}",
  "html":"<p>Hi {{name}}</p><a href=\"{{unsubscribe_url}}\">Unsubscribe</a>"}'          # => {"id":"TPL",…}
curl -s -H "$H" localhost:8087/campaigns -d '{"name":"December","template_id":"TPL","segment_id":"SEG"}'  # => {"id":"CMP",…}
curl -s -H "$H" -X POST localhost:8087/campaigns/CMP/send
curl -s -H "$H" localhost:8087/campaigns/CMP      # status, sent/failed/skipped counts
```

## Templates

`{{var}}` placeholders are replaced per contact. Available: `email`, `name`,
`unsubscribe_url`, and every key in the contact's `attributes`. Unknown
variables render as empty. Values are HTML-escaped in the `html` part. Each
email also carries `List-Unsubscribe` and `List-Unsubscribe-Post` headers
(RFC 8058 one-click).

## API

| Method | Path | Description |
|---|---|---|
| GET | `/healthz` | `{"ok":true,"service":"send","version":"0.1.0"}` (no auth) |
| POST / GET | `/contacts` | Create `{"email","name","tags":[],"attributes":{},"unsubscribed":false}` / list (`?tag=`) |
| GET / PUT / DELETE | `/contacts/{id}` | Read / replace / delete a contact. Leaving out `unsubscribed` keeps it as it is |
| POST / GET | `/segments` | Create `{"name","tags":[],"match":"any\|all"}` (no tags = everyone) / list with member counts |
| GET / PUT / DELETE | `/segments/{id}` | Read / replace / delete |
| GET | `/segments/{id}/contacts` | Subscribed contacts in the segment |
| POST / GET | `/templates` | Create `{"name","subject","text","html"}` (text or html required) / list |
| GET / PUT / DELETE | `/templates/{id}` | Read / replace / delete |
| POST | `/templates/{id}/preview` | Render with `{"vars":{…}}` |
| POST / GET | `/campaigns` | Create `{"name","template_id","segment_id"?,"from"?}` (no segment = all subscribed contacts) / list |
| GET | `/campaigns/{id}` | Status `draft`, `sending`, `sent` (or `interrupted` after a restart mid-send) and counts |
| POST | `/campaigns/{id}/send` | Start sending in the background → 202. 409 if already sent, 503 if SMTP is not configured |
| GET | `/log` | Send log, newest first. Filters: `campaign_id`, `status` (`sent\|failed\|skipped`), `limit` (≤1000) |
| GET / POST | `/unsubscribe/{token}` | Signed link from each email (no API key). GET shows a page with a button and changes nothing, so mail scanners that open links cannot unsubscribe people. POST unsubscribes |

Errors are `{"error":"message"}` with a matching status code. Contacts who
unsubscribe are excluded from segments and skipped if they unsubscribe
mid-campaign. The log keeps the most recent 20,000 entries.

## Configuration

| Env | Default | Description |
|---|---|---|
| `PORT` | `8087` | Listen port |
| `KEPT_DATA` | `./data` | Data directory (state in `send.json`) |
| `KEPT_API_KEY` | — | If set, every route except `/healthz` and `/unsubscribe/{token}` requires `Authorization: Bearer <key>` |
| `KEPT_SMTP_HOST` | — | SMTP server; sending is disabled until set |
| `KEPT_SMTP_PORT` | `587` | `465` uses implicit TLS; other ports use STARTTLS when offered |
| `KEPT_SMTP_USER` / `KEPT_SMTP_PASS` | — | PLAIN auth (only over TLS, or to localhost) |
| `KEPT_SMTP_FROM` | — | Default From, e.g. `News <news@example.com>`; a campaign's `from` overrides it |
| `KEPT_SEND_RATE` | `10` | Max emails per second per campaign |
| `KEPT_PUBLIC_URL` | `http://localhost:$PORT` | Public base URL used in unsubscribe links |

## Licence

AGPL-3.0-or-later. See [LICENSE](LICENSE).
