// zsql-lsp sits between Zed and sqls. It forwards all LSP traffic unchanged,
// except code actions and the sqls commands they trigger: Zed drops
// workspace/executeCommand results and sends no command arguments sqls needs,
// so this proxy supplies the arguments and shows results via window/showDocument.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

func main() {
	sqlsPath := flag.String("sqls", "sqls", "path to the sqls binary")
	flag.Parse()

	// A stable per-user path keeps an open results tab valid across server restarts.
	cache, err := os.UserCacheDir()
	if err != nil {
		fatal(err)
	}
	dir := filepath.Join(cache, "zsql")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fatal(err)
	}

	cmd := exec.Command(*sqlsPath, flag.Args()...)
	cmd.Stderr = os.Stderr
	toSqls, err := cmd.StdinPipe()
	if err != nil {
		fatal(err)
	}
	fromSqls, err := cmd.StdoutPipe()
	if err != nil {
		fatal(err)
	}
	if err := cmd.Start(); err != nil {
		fatal(fmt.Errorf("starting sqls (%s): %w", *sqlsPath, err))
	}

	p := newProxy(os.Stdout, toSqls, filepath.Join(dir, "results.txt"))
	go func() {
		p.pumpClient(os.Stdin)
		toSqls.Close() // Zed went away: let sqls exit.
	}()
	p.pumpServer(fromSqls)
	io.Copy(io.Discard, fromSqls)
	if err := cmd.Wait(); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "zsql-lsp:", err)
	os.Exit(1)
}
