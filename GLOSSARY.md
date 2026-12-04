# amazon-photos Domain Glossary

Zero-side-effect, strongly typed Go SDK (`pkg/aphotos`) and automation-friendly CLI (`aphotos`) for the unofficial Amazon Photos / Drive v1 Web API. Architectural decisions live in `docs/adr/0001-sdk-architecture.md` and `docs/adr/0002-cli-and-json-contract.md`.

## Terms

- **aphotos** — Public Go SDK package (`pkg/aphotos`) and CLI binary (`cmd/aphotos`).
- **Client** — Stateless, concurrency-bounded Amazon Photos API client created via `aphotos.NewClient` with zero I/O side effects on construction.
- **Region** — Explicit Amazon marketplace identifier (`us`, `ca`, `uk`, `jp`, or EU TLD such as `de`, `fr`, `it`, `es`) determining `DriveURL`, `UploadURL` (`cdproxy`), `ThumbnailURL`, and canonical regional cookies.
- **EvidenceStatus** — `verified` (backed by recorded account verification, US) or `experimental` (static/PR protocol route).
- **Node** — Remote Amazon Photos / Drive object (`FILE`, `FOLDER`, `VISUAL_COLLECTION`) with preserved `Raw` JSON.
- **Root Node** — Account top-level folder (`isRoot: true`), resolved via `GET /nodes?filters=isRoot:true`, supplying `ownerId`.
- **Visual Collection (Album)** — A `Node` with `kind: "VISUAL_COLLECTION"` whose members are managed via `/nodes/{id}/children`.
- **ContentDate** — Media capture timestamp (`contentProperties.contentDate`), distinct from cloud node `CreatedDate`.
- **Canonical Wire Cookies** — Hyphenated browser cookie names (`session-id`, `ubid-main`, `at-main`, `ubid-acb<tld>`, `at-acb<tld>`); underscore aliases are normalized at construction.
- **Session ID Header** — Required `x-amzn-sessionid` header populated from normalized `session-id`.
- **Confirmed vs. Unconfirmed Upload** — An upload via `cdproxy/nodes` is `confirmed` only on HTTP 200/201 with a verifiable remote node ID; otherwise `unconfirmed` and requires reconciliation.
- **Envelope** — Versioned CLI `--json` output wrapper (`ok`, `data`, `error`, `meta`) paired with deterministic exit codes.
- **Usage** — Account storage breakdown across categories (`photo`, `video`, `other`, `doc`) with `billable` and `total` byte/file counts and `lastCalculated`.
- **Redact** — Central sanitizer that strips cookies, `x-amzn-sessionid`, tokens, and pre-signed query strings from errors and logs.
