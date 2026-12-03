# zed-db

A SQL client inside [Zed](https://zed.dev). It supports SQLite and MySQL (MariaDB works too), and Zed's own vim mode works as normal.

- **Schema-aware completion.** Completes tables and columns from the database you're connected to, with column types in the docs panel.
- **Saved connections.** Keep several connections in Zed settings and switch between them from the code actions menu.
- **Run queries.** Run the selection, or the block under the cursor, and see the results in a Zed buffer.

The database work is done by [sqls](https://github.com/sqls-server/sqls), which is built on `go-sql-driver/mysql` and `mattn/go-sqlite3`. This repository adds no database drivers of its own.

## How it works

```
Zed ──LSP──▶ zsql-lsp ──LSP──▶ sqls ──database/sql──▶ SQLite / MySQL
```

- The Zed extension (`src/lib.rs`) finds `zsql-lsp` and `sqls`, and passes your connections from Zed settings to sqls.
- `zsql-lsp` forwards all LSP traffic to sqls unchanged, except code actions:
  - Zed only runs code-action commands that the server advertises, and sqls advertises none. The proxy advertises them.
  - Zed throws away the results of `workspace/executeCommand`. The proxy writes the results to a file and opens it with `window/showDocument`.
  - Zed sends no arguments for "switch connection". The proxy offers one action per saved connection.
  - With no selection, sqls runs the whole file. The proxy sends only the block under the cursor, so a stray `DELETE` elsewhere in the file never runs by accident.

## Install

1. In Zed, install the **SQL** extension. It provides the SQL language that this extension attaches to.
2. Install this extension: run `zed: install dev extension` and select this directory. Zed builds it with Rust, so install Rust through [rustup](https://rustup.rs) first.
3. Add your connections (below), then open a `.sql` file.

On first start, the extension downloads `zsql-lsp` and `sqls` for your platform from this repository's latest release. If either is already on your `PATH`, it uses that instead.

## Release

Push a tag such as `v0.1.0`. `.github/workflows/release.yml` builds `zsql-lsp` and `sqls` for Linux (amd64, arm64), macOS (arm64, amd64) and Windows (amd64), and attaches them to a GitHub release. The Linux builds are static, so they also run on NixOS. sqls is built from source because its upstream macOS release is Intel-only.

## Configure connections

Add your connections to Zed's `settings.json`, globally or per project in `.zed/settings.json`:

```json
{
  "lsp": {
    "zsql": {
      "settings": {
        "connections": [
          { "alias": "notes", "driver": "sqlite3", "dataSourceName": "/home/me/notes.db" },
          { "alias": "shop", "driver": "mysql", "dataSourceName": "user:password@tcp(127.0.0.1:3306)/shop" }
        ]
      }
    }
  }
}
```

The first connection is active when Zed starts. The format is sqls' own: see [sqls configuration](https://github.com/sqls-server/sqls#configuration) for host/port fields and SSH tunnels. If no `settings` block is present, sqls reads `~/.config/sqls/config.yml`.

Passwords in these files are stored in plain text.

## Use

Open a `.sql` file and open the code actions menu (`ctrl-.`, or `g .` in vim normal mode):

| Action | Effect |
| --- | --- |
| Execute query | Runs the blank-line-separated block under the cursor. |
| Execute selection | Runs the selected text (for example after `vip` in vim). |
| Use connection: *name* | Switches to that connection. Completion follows. |
| Show tables / Show databases | Lists them for the active connection. |

Results open in a `results.txt` buffer, kept in your user cache directory (`~/.cache/zsql` on Linux, `~/Library/Caches/zsql` on macOS). Each run overwrites it, and the header shows the connection and the query. In vim, `ctrl-o` jumps back to your query.

After a statement containing `CREATE`, `ALTER`, `DROP` or `RENAME`, the proxy reconnects so completion sees the new schema.

## Develop

```sh
cd zsql-lsp && go test ./...      # needs sqls on PATH; drives a real sqls with SQLite
cargo build --release --target wasm32-wasip2
```

If you set `lsp.zsql.binary.path`, Zed starts that binary directly and skips the extension. Pass the sqls path yourself with `"arguments": ["-sqls", "/path/to/sqls"]`, or keep sqls on `PATH`.
