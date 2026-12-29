# Writing the documentation

This guide is for the engineers who write the UCS documentation: where a page goes, what the gates check, and when a change is done. The site configuration is [`mkdocs.yml`](../mkdocs.yml); the CI job is `docs` in [the workflow](../.github/workflows/ci.yml).

This page is excluded from the site (`exclude_docs` in `mkdocs.yml`), so it may link to files outside `docs/`. Pages that are published may not; see [Links](#links).

## Layout

The pages follow Diátaxis: each section answers one kind of question, and a page stays in the section that matches its question.

| Section            | Question it answers                              | Pages                                                                                                                                  |
| ------------------ | ------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------- |
| `index.md`         | What UCS is, and where to start.                 | The overview and the table of the sections.                                                                                            |
| `getting-started/` | How to reach a first result.                     | `quickstart.md`                                                                                                                        |
| `how-to/`          | How to accomplish a task.                        | `run-server`, `scope-read-tokens`, `run-agent`, `administer-with-ucsctl`, `backup-restore`, `migrate-storage`, `embed-reader`, `debug` |
| `reference/`       | What exactly the interface is.                   | `rest-api`, `cli/ucsd`, `cli/ucsctl`, `go-api`, `source-schema`, `configuration`                                                       |
| `explanation/`     | Why UCS is built this way.                       | `architecture`, `resolution`, `revisions`, `read-policy`, `storage-model`                                                              |
| `adr/`             | Which alternatives were considered and rejected. | `index`, `template`, and the numbered records                                                                                          |
| `specs/index.md`   | What the specification asked for.                | Links to `specs/` at the repository root                                                                                               |

The navigation in `mkdocs.yml` lists every page in this order. A page that exists but is in neither `nav` nor `exclude_docs` fails the strict build.

## Hand-written and generated pages

- Hand-written: every page except the two CLI reference pages.
- Generated: `reference/cli/ucsd.md` and `reference/cli/ucsctl.md`. The script `scripts/genclidoc` renders them from the help text of the commands; they start with a comment that marks them as generated, and the gate configuration excludes them from markdownlint and Vale. Regenerate them with `make docs-generate`, never edit them.
- Rendered, not copied: `reference/rest-api.md` is a hand-written page around a Redoc view of `api/openapi.yaml`. The hook `tools/docs/mkdocs_hooks.py` hands the contract to the build under its repository path, so the file has one home and the page always shows the current contract.
- The toolchain: `tools/docs/requirements.txt` (Python), `tools/docs/package.json` (Node) and `.python-version` (the Python floor). The gate configuration lives at the repository root: `.markdownlint-cli2.yaml`, `.prettierrc`, `.prettierignore`, `.vale.ini`, `lychee.toml` and `.spectral.yaml`.

## Run the gates

```sh
make docs-install   # once: .venv/, tools/docs/node_modules and the Vale styles
make docs-serve     # preview on http://127.0.0.1:8000 with live reload
make docs-format    # prettier and the markdownlint fixes, in place
make docs-generate  # after a flag or command changes: the CLI reference pages
make docs-check     # the gate, the same one the CI docs job runs
```

`make docs-install` needs `python3` (3.10 or newer, the supported floor; the current pins also run on 3.9, the Python of the macOS Command Line Tools; `PYTHON=` selects another interpreter), Node 22 or newer with npm, and `vale` and `lychee` on `PATH` (`brew install vale lychee`).

`make docs-check` runs five targets and stops at the first failure:

1. `docs-lint`: markdownlint-cli2, `prettier --check`, then `vale --minAlertLevel error`.
2. `docs-link-check`: lychee in offline mode, so local files and `#fragments` are checked and remote links are skipped.
3. `docs-api-lint`: spectral on `api/openapi.yaml` with `.spectral.yaml`.
4. `docs-cli-check`: the CLI reference pages are regenerated into a temporary directory and compared with the committed ones, so a help text that changed without a regeneration fails here.
5. `docs-build`: `mkdocs build --strict --clean` into `site/`. Every warning fails the build.

The CI `docs` job runs the same two targets on Python 3.10 with Node 22 and on Python 3.15 with Node 26. It starts only when a push or pull request touches a documentation input (the `docs-changes` job holds the list), and a skipped run counts as a pass for a required check.

## Rules a page satisfies

### Structure

markdownlint runs with its default rules. The ones that come up most: the first line is the H1; headings, lists and fenced blocks have blank lines around them; fenced code blocks name their language; no inline HTML, except the `<redoc>` element. Line length has no limit (MD013 is off).

### Formatting

prettier formats Markdown and YAML with `proseWrap: preserve` and never touches code blocks: it aligns tables, removes doubled blank lines and normalizes emphasis and list markers; your words, your line wrap and your examples stay as written. `make docs-format` applies it.

### Prose

Vale applies the Microsoft writing style to `docs/`, `README.md` and `CONTRIBUTING.md`. The gate counts errors only. The errors you will meet: write contractions (`don't`, not `do not`); no `e.g.` or `i.e.`; no spaces around an em dash; punctuation inside the quotation marks; avoid `backend` and `and so on`; and every word must be in the spelling dictionary. Add a project term (UCS, `ucsd`, `ETag`, Diátaxis) to `.vale/styles/config/vocabularies/UCS/accept.txt`, one per line. Plain `vale docs` also shows the warnings and suggestions; aim for zero, but they don't fail the gate.

### Links

- Link pages with relative paths that end in `.md`, for example `[Quickstart](getting-started/quickstart.md)`. MkDocs turns them into the final links and validates them.
- A `#fragment` must match the slug of a heading on the target page: lowercase, words joined with hyphens, punctuation dropped (`## Read policy` is `#read-policy`). Keep headings ASCII; lychee and MkDocs disagree on other scripts.
- A published page never links to a file outside `docs/` with a relative path. Link the repository instead, with an absolute address such as `https://github.com/brambrist/ucs/blob/main/specs/001-unified-config/spec.md`.
- Links inside code blocks aren't checked.

### The OpenAPI contract

Edit `api/openapi.yaml`; see [api/README.md](../api/README.md). Every operation carries a lowerCamelCase `operationId` and a tag declared in the top-level `tags`.

## Writing aids

- Diagrams: a fenced block with the language `mermaid`. The theme renders them itself and loads Mermaid 11 from a CDN on a page that has one, the only third-party request the site makes. Fonts are system fonts and Redoc is bundled, so every other page renders the same way on an intranet.
- Admonitions: `!!! note "Title"` for a note, `??? note "Title"` for a collapsible one. Tabbed blocks and key sequences (`++ctrl+c++`) are enabled too.
- Code blocks get a copy button; every heading gets an anchor link.

## Definition of done

A documentation change is done when all of this holds:

1. `make docs-check` passes locally.
2. Every new page is in the `nav` of `mkdocs.yml`, in the section its question belongs to.
3. Generated pages were regenerated by their script, not edited.
4. The links to the specifications are absolute GitHub URLs.
5. `make check && make verify` still pass; they cover the Go tree the documentation describes.
