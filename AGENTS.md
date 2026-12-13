<!-- gitnexus:start -->
# GitNexus — Code Intelligence

This project is indexed by GitNexus as **wuwaRAG** (3182 symbols, 5022 relationships, 90 execution flows).

> Index stale? Run `node .gitnexus/run.cjs analyze --index-only` from the project root — it auto-selects an available runner. No `.gitnexus/run.cjs` yet? Bootstrap with `npx`, `bunx`, or `pnpm dlx` — e.g. `bunx gitnexus@latest analyze` (npm 11 npx crash; #1939).

## Always Do

- **MUST run impact before editing.** Use `impact({target: "symbolName", direction: "upstream"})` or `node .gitnexus/run.cjs impact "symbolName" --direction upstream --repo .`; report callers, processes, and risk. Never substitute grep for graph analysis.
- **MUST analyze graph changes before committing.** Use `detect_changes({scope: "all"})` (MCP) or `node .gitnexus/run.cjs detect-changes --scope all --repo .` (CLI fallback). `partial: true` or `truncated: true` is not a clean check — a zero means unseen, not unaffected; re-run it. For regression review: `detect_changes({scope: "compare", base_ref: "main"})` or `node .gitnexus/run.cjs detect-changes --scope compare --base-ref "main" --repo .`.
- MUST warn on HIGH/CRITICAL `risk` pre-edit; never use `riskSharedAxes` to waive a HIGH/CRITICAL `risk` warning. Compare File/symbol: MCP File omits axes; Graph-RAG expands File.
- **MUST treat `risk: UNKNOWN` as unresolved, not as low.** An empty caller set is not evidence the symbol is unused — it can also mean the callers are not resolvable by the index (plain-object property access, dynamic dispatch, cross-language calls). `impact` pairs `UNKNOWN` with a `riskNote` saying so. Confirm with a text search before treating the symbol as safe to change or delete; do not proceed on the strength of a zero.
- **MUST use `query({search_query: "concept"})` for concepts/flows, `context({name: "symbolName"})` for a named symbol, or `impact` for blast radius, on read-only callers, dependencies, imports, or execution flow.** Graph first; text search only for empty/`UNKNOWN`/literals.
- For security review, `explain({target: "fileOrSymbol"})` lists taint findings (source→sink flows; needs `analyze --pdg`).

## Never Do

- NEVER edit a function, class, or method before MCP/CLI impact analysis.
- NEVER ignore HIGH or CRITICAL risk warnings from impact analysis, and never read `UNKNOWN` as an all-clear — it means the walk could not answer, which is the one verdict that requires confirming by other means.
- NEVER rename symbols with find-and-replace — use `rename` which understands the call graph.
- NEVER commit before MCP/CLI graph change analysis.

## Resources

| Resource | Use for |
| --- | --- |
| `gitnexus://repo/wuwaRAG/context` | Codebase overview, check index freshness |
| `gitnexus://repo/wuwaRAG/clusters` | All functional areas |
| `gitnexus://repo/wuwaRAG/processes` | All execution flows |
| `gitnexus://repo/wuwaRAG/process/{name}` | Step-by-step execution trace |

## CLI

| Task | Read this skill file |
| --- | --- |
| Understand architecture / "How does X work?" | `.claude/skills/gitnexus-exploring/SKILL.md` |
| Blast radius / "What breaks if I change X?" | `.claude/skills/gitnexus-impact-analysis/SKILL.md` |
| Trace bugs / "Why is X failing?" | `.claude/skills/gitnexus-debugging/SKILL.md` |
| Rename / extract / split / refactor | `.claude/skills/gitnexus-refactoring/SKILL.md` |
| Tools, resources, schema reference | `.claude/skills/gitnexus-guide/SKILL.md` |
| Index, status, clean, wiki CLI commands | `.claude/skills/gitnexus-cli/SKILL.md` |
| Work in the Server area (45 symbols) | `.claude/skills/gitnexus-area-server/SKILL.md` |
| Work in the Rag area (44 symbols) | `.claude/skills/gitnexus-area-rag/SKILL.md` |
| Work in the Db area (30 symbols) | `.claude/skills/gitnexus-area-db/SKILL.md` |
| Work in the Web_redesign area (17 symbols) | `.claude/skills/gitnexus-area-web-redesign/SKILL.md` |
| Work in the Web area (15 symbols) | `.claude/skills/gitnexus-area-web/SKILL.md` |
| Work in the Auth area (10 symbols) | `.claude/skills/gitnexus-area-auth/SKILL.md` |
| Work in the Parser area (8 symbols) | `.claude/skills/gitnexus-area-parser/SKILL.md` |
| Work in the Admin area (7 symbols) | `.claude/skills/gitnexus-area-admin/SKILL.md` |
| Work in the Ingest area (7 symbols) | `.claude/skills/gitnexus-area-ingest/SKILL.md` |
| Work in the Fetcher area (5 symbols) | `.claude/skills/gitnexus-area-fetcher/SKILL.md` |
| Work in the Config area (5 symbols) | `.claude/skills/gitnexus-area-config/SKILL.md` |

<!-- gitnexus:end -->

## Project Workflow Rules

### Mandatory Auto-Push to GitHub After Code Updates
- **Always commit and push after completing code updates in this repository.** The repository owner explicitly authorizes automatically committing and pushing verified updates to `origin main` on GitHub after code, script, config, or UI changes without waiting for a separate push request.
- **Pre-push verification checklist:**
  1. Run relevant checks after the final edit (`go test -count=1 ./internal/...`, `./scripts/smoke-web.sh` when `web_redesign/` changes, and `node .gitnexus/run.cjs detect-changes --scope all --repo .`).
  2. Inspect `git status` and stage only intended files. Never stage or commit secrets or local-only files (`.env`, `github-credential`, `data/*.db`, `bin/`, `recap/`, `3D_Model/`, `output_sistem.md`, `.gitnexus/`).
  3. Create a clear commit message and run `git push origin main` (if remote auth fails, read `github_token` from `.env` silently via `GIT_ASKPASS` without printing or exposing any credentials/tokens in output).
- **Failure handling:** Never force-push or push failing tests. If checks fail or `git push` returns an error, stop and report the exact failure.
