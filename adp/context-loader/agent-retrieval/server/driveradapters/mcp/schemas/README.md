# MCP tool schema configuration

Tool metadata and JSON schemas are maintained in this directory to make extension and LLM understanding easier.

## File specification

| File | Description |
|------|------|
| `tools_meta.json` | Tool meta information (name, description), add entries here for new tools |
| `{tool_key}.json` | Tool schema, including the `input_schema` and `output_schema` keys |
| `locales/<locale>/compact_descriptions.json` | Short wording of `/mcp-compact`, by tool and path (`description`, or a path under `input_schema`; null removes a text; `*` covers the shared parameters). When a tool on that entry gains or loses a parameter, or its behaviour changes, update it here in both locales; the definitions are sent again with every model call, so keep them short |

## Steps to add a tool

1. Add `{tool_key}: { "name": "...", "description": "..." }` in `tools_meta.json`
2. Add `{tool_key}.json`, containing two JSON Schema objects `input_schema` and `output_schema`
3. Register the tool in `app.go` (`loadToolMeta` and `loadToolSchemas` are already centralized, so `schemas.go` does not need to be changed)

## Documentation

Every tool must also appear in the hand-written tool catalogues:

- the "工具目录" table in `docs/api/context-loader/mcp.yaml`, including its `/mcp-compact` column;
- the MCP tool tables in `help/zh/manual/context-loader.md` and `help/en/manual/context-loader.md`.

`tool_catalog_docs_test.go` compares these catalogues with `tools_meta.json` and fails when a tool is added, renamed or removed without updating them.
