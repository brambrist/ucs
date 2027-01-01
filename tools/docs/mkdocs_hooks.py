"""MkDocs hooks of the UCS documentation site (listed under `hooks` in mkdocs.yml).

The OpenAPI contract lives in api/openapi.yaml at the repository root, outside
docs/, so that it stays the single source for the server, the clients and the
reference page. mkdocs-redoc-tag renders only files MkDocs knows about, so
`on_files` hands the contract to MkDocs under its repository path. The path
inside docs/ is virtual: nothing is copied into docs/, and the build reads the
original file.

Run by MkDocs itself; see docs/README.md.
"""

from pathlib import Path

from mkdocs.structure.files import File

OPENAPI_SOURCE = "api/openapi.yaml"


def on_files(files, config):
    """Expose api/openapi.yaml to MkDocs as if it were docs/api/openapi.yaml."""
    if any(f.src_uri == OPENAPI_SOURCE for f in files):
        return files
    root = Path(config["config_file_path"]).resolve().parent
    files.append(
        File(
            OPENAPI_SOURCE,
            src_dir=str(root),
            dest_dir=config["site_dir"],
            use_directory_urls=config["use_directory_urls"],
        )
    )
    return files
