# zed-db

SQL completion for [Zed](https://zed.dev), and the completion half of the SQL client in the Zed fork [shaunakpandit/zed](https://github.com/shaunakpandit/zed) (branch `zsql`). It supports SQLite, MySQL (MariaDB works too) and PostgreSQL.

- **Schema-aware completion.** Completes tables and columns from the database you're connected to, with column types in the docs panel.
- **Follows the fork's Database panel.** In the fork, you run queries, see results, and pick the connection, database and schema in a panel under the editor. Completion switches with the panel, and logs in with the passwords the panel keeps in the system keychain.

The database work for completion is done by [sqls](https://github.com/sqls-server/sqls). This repository adds no database drivers of its own.

## How it works

```
Zed ──LSP──▶ zsql-lsp ──LSP──▶ sqls ──database/sql──▶ SQLite / MySQL / PostgreSQL
 └─ Database panel ─ zsql/session ─▶ zsql-lsp
```

- The Zed extension (`src/lib.rs`) finds `zsql-lsp` and `sqls`, and passes your connections from Zed settings to sqls.
- `zsql-lsp` forwards all LSP traffic. The fork's Database panel sends it a `zsql/session` notification with its connection, database and keychain password, whenever they change and after statements that change the schema. The proxy then:
  1. writes the password and database into that connection's string in sqls' configuration (sqls uses a connection string as is),
  2. reconnects sqls to it.
- Zed re-sends the configuration without passwords on every settings change, and the proxy fills them in again.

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

The format is sqls' own: see [sqls configuration](https://github.com/sqls-server/sqls#configuration) for host/port fields and SSH tunnels. If no `settings` block is present, sqls reads `~/.config/sqls/config.yml`.

Passwords in these files are stored in plain text. The fork's connection form saves connections without them and keeps the passwords in the system keychain.

## Use

Open a `.sql` file: completion offers the active connection's tables and columns. In stock Zed, the active connection is the first one in the list.

In the fork, the Database panel (`database client: toggle focus`) runs queries with ctrl-enter (cmd-enter on macOS) and shows the results in a grid. It also manages connections, putting passwords in the system keychain rather than in settings, and picks the connection, database and schema. Completion follows whatever the panel picks.

## Develop

```sh
cd zsql-lsp && go test ./...      # needs sqls on PATH; drives a real sqls with SQLite
cargo build --release --target wasm32-wasip2
```

If you set `lsp.zsql.binary.path`, Zed starts that binary directly and skips the extension. Pass the sqls path yourself with `"arguments": ["-sqls", "/path/to/sqls"]`, or keep sqls on `PATH`.
