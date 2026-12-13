package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/GoreeCloud/database/internal/provision"
)

func run(args []string, out, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "plan" {
		fmt.Fprintln(stderr, "usage: gc-database plan PROJECT (offline only)")
		return 2
	}
	p, err := provision.Preview(args[1])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(p); err != nil {
		fmt.Fprintln(stderr, "unable to write preview")
		return 1
	}
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }
