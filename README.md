# gootrjberg

[![Continuous Integration](https://github.com/rejoansardar23/gootrjberg/actions/workflows/continuous-integration.yml/badge.svg)](https://github.com/rejoansardar23/gootrjberg/actions/workflows/continuous-integration.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/rejoansardar23/gootrjberg/v9.svg)](https://pkg.go.dev/github.com/rejoansardar23/gootrjberg/v9)

**gootrjberg** is a Docker-based API for PDF. It converts web pages and office documents to PDF, then merges, stamps and signs them, makes them archival or accessible, and delivers them.

Send your files via `multipart/form-data`, get a PDF back. No need to manage Chromium, LibreOffice, or fonts yourself.

## Quick Start

```bash
git clone https://github.com/rejoansardar23/gootrjberg.git
cd gootrjberg
docker compose -f docker-compose.local.yml up --build
```

Convert a URL to PDF:

```bash
curl \
  --request POST http://localhost:3000/forms/chromium/convert/url \
  --form url=https://sparksuite.github.io/simple-html-invoice-template/ \
  -o invoice.pdf
```

Make it a PDF/A-2b in the same request:

```bash
curl \
  --request POST http://localhost:3000/forms/chromium/convert/url \
  --form url=https://sparksuite.github.io/simple-html-invoice-template/ \
  --form 'stages=[{"op":"remediate","profile":"PDF/A-2b"}]' \
  -o invoice.pdf
```

The [upstream upgrade guide](https://gotenberg.dev/docs/getting-started/upgrade) describes API changes from version 8 to version 9.

## Features

- **HTML, URL, Markdown to PDF** via Headless Chromium
- **Office documents to PDF** via LibreOffice (100+ formats)
- **Merge, split, select, rotate, stamp** PDFs, and **fill or flatten** their forms
- **PDF/A and PDF/UA**: validate, then remediate until the PDF conforms, Factur-X included
- **Sign, timestamp, encrypt, redact, optimize** PDFs
- **Render pages as images**, and screenshots of URLs and HTML
- **Read and write metadata, bookmarks and attachments**

See the [upstream API documentation](https://gotenberg.dev/docs) for compatible routes and flags.

## Contributing

- Contributing guide: [CONTRIBUTING.md](CONTRIBUTING.md)
- Bug reports: [GitHub Issues](https://github.com/rejoansardar23/gootrjberg/issues)
- Questions and feedback: [GitHub Discussions](https://github.com/rejoansardar23/gootrjberg/discussions)
- Security vulnerabilities: [SECURITY.md](SECURITY.md)

## Sponsors

If you want to support the original upstream project, consider [**becoming a sponsor**](https://github.com/sponsors/gulien).

**Historic & GitHub Sponsors**

- [TheCodingMachine](https://thecodingmachine.com/)
- [pdfme](https://pdfme.com/)
- [PDFBolt](https://pdfbolt.com)
- [FileToPDF.dev](https://filetopdf.dev)

**Powered By**

- [Docker](https://docs.docker.com/docker-hub/repos/manage/trusted-content/dsos-program/)
- [JetBrains](https://www.jetbrains.com/community/opensource/)

## Source dependencies and licenses

The local image builds the LibreOfficeKit CLI from a pinned commit of
[vendor-gootenberg-lok](https://github.com/rejoansardar23/vendor-gootenberg-lok).
The Go module pins [vendor-gootenberg-litho](https://github.com/rejoansardar23/vendor-gootenberg-litho)
for PDF operations. The linked repositories provide the source and license
terms for those components. Litho is available under the GNU AGPL v3.0.
