# go-spreadsheet-llm-encoder

A Go implementation of the [SpreadsheetLLM](https://arxiv.org/abs/2407.09025) encoding algorithm. Compresses Excel spreadsheets into a compact JSON representation optimised for consumption by large language models, significantly reducing token usage compared to naive serialisation.

## How it works

The encoder applies three successive compression stages:

1. **Structural anchor detection** — identifies rows and columns that act as structural boundaries (headers, separators, etc.) and keeps only cells within a neighbourhood of distance `k` around them.
2. **Inverted index** — maps each unique cell value to the list of cell references that contain it, then merges contiguous ranges (e.g. `A1,A2,A3` → `A1:A3`).
3. **Format & semantic aggregation** — groups cells that share the same format or semantic type (date, email, number, etc.) into contiguous regions, further reducing repetition.

A **vanilla** mode is also available, which produces a simpler markdown-style text dump without any compression.

Compression metrics (token counts and ratios at each stage) are included in every output file.

## Binaries

| Binary | Description |
|---|---|
| `spreadsheet-llm-encode` | CLI tool — encodes one file at a time |
| `spreadsheet-llm-server` | HTTP server with a web UI and an async job API |

## Building

```sh
go build ./cmd/spreadsheet-llm-encode
go build ./cmd/spreadsheet-llm-server
```

Or build both with:

```sh
go build ./...
```

## CLI usage

```
spreadsheet-llm-encode [flags] <excel-file>
```

| Flag | Default | Description |
|---|---|---|
| `-o`, `-output` | `<input>_spreadsheetllm.json` | Output file path |
| `-k` | `2` | Neighbourhood distance around structural anchors |
| `-vanilla` | false | Produce a plain text markdown-style encoding instead |

**Examples**

```sh
# Full SpreadsheetLLM encoding
spreadsheet-llm-encode report.xlsx

# Write to a specific path
spreadsheet-llm-encode -o out/report.json report.xlsx

# Vanilla (plain text) encoding
spreadsheet-llm-encode -vanilla report.xlsx
```

## HTTP server

```
spreadsheet-llm-server [-addr <host:port>]
```

| Flag | Default | Description |
|---|---|---|
| `-addr` | `:8080` | Listen address |

### Endpoints

| Method | Path | Description |
|---|---|---|
| `GET` | `/` | Web UI |
| `POST` | `/encode` | Synchronous encode — returns the result directly |
| `POST` | `/api/jobs` | Create an async encoding job |
| `GET` | `/api/jobs/{id}` | Poll job status |
| `GET` | `/api/jobs/{id}/download` | Download completed job output |
| `GET` | `/healthz` | Health check |

#### Synchronous encode (`POST /encode`)

Upload one or more `.xlsx` files as `multipart/form-data`. When a single file is uploaded the encoded result is returned directly; multiple files are returned as a `.zip` archive.

| Form field | Description |
|---|---|
| `file` | Excel file(s) to encode (repeat for multiple) |
| `k` | Neighbourhood distance (integer, default `2`) |
| `vanilla` | `true` to use vanilla encoding |

#### Async jobs (`POST /api/jobs`)

Same form fields as `/encode`. Returns `202 Accepted` with a job object:

```json
{
  "id": "abc123",
  "status": "queued",
  "percent": 0,
  "stage": "",
  "created_at": "2026-04-30T12:00:00Z"
}
```

Poll `GET /api/jobs/{id}` until `status` is `"complete"` or `"error"`. On completion a `download_url` field is populated. Possible status values: `queued`, `running`, `complete`, `error`.

## Docker

```sh
# Build the image
docker build -t spreadsheet-llm-encoder .

# Run the HTTP server (default)
docker run -p 8080:8080 spreadsheet-llm-encoder

# Run the CLI tool instead
docker run --rm -v "$PWD:/data" spreadsheet-llm-encoder \
  spreadsheet-llm-encode /data/report.xlsx
```

The image exposes port `8080`. The default entrypoint is `spreadsheet-llm-server`; pass `spreadsheet-llm-encode` as the command to use the CLI.

## Output format

The full encoding is a JSON file with the following top-level structure:

```json
{
  "file_name": "report.xlsx",
  "sheets": {
    "Sheet1": {
      "structural_anchors": { "rows": [1, 5], "columns": ["A", "B"] },
      "cells": { "Header": ["A1", "B1:B3"] },
      "formats": { "bold|centered": ["A1:C1"] },
      "numeric_ranges": { "0–100": ["B2:B10"] }
    }
  },
  "compression_metrics": {
    "sheets": {
      "Sheet1": {
        "original_tokens": 1200,
        "after_anchor_tokens": 400,
        "after_inverted_index_tokens": 180,
        "after_format_tokens": 120,
        "final_tokens": 95,
        "overall_ratio": 12.63
      }
    },
    "overall": { "overall_ratio": 12.63 }
  }
}
```

## Requirements

- Go 1.25+
- Input files must be `.xlsx` format (uses [excelize](https://github.com/xuri/excelize))
