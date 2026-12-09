// zsql-lsp sits between Zed and sqls. It forwards all LSP traffic, writing the passwords and
// databases that the Zed fork's Database panel sends (zsql/session) into sqls' configuration,
// so completion follows the panel. Queries run in the panel itself, not through sqls.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
)

func main() {
	sqlsPath := flag.String("sqls", "sqls", "path to the sqls binary")
	flag.Parse()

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

	p := newProxy(os.Stdout, toSqls)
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
