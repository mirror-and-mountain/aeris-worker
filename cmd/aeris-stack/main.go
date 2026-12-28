// Command aeris-stack inspects and assembles the worker's environment templates
// for image publishing.
//
//	aeris-stack apps SOURCE             print the registered app IDs as a JSON array
//	aeris-stack assemble SOURCE APP OUT write APP's flat build context to OUT
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/mirror-and-mountain/aeris-worker/internal/stack"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "aeris-stack:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) < 2 {
		return usage()
	}
	files, err := stack.Load(args[1])
	if err != nil {
		return err
	}
	if err := stack.ValidateRegistered(files); err != nil {
		return err
	}
	switch {
	case args[0] == "apps" && len(args) == 2:
		return json.NewEncoder(stdout).Encode(stack.Apps(files))
	case args[0] == "assemble" && len(args) == 4:
		assembled, err := stack.Assemble(files, args[2])
		if err != nil {
			return err
		}
		return stack.Write(args[3], assembled)
	}
	return usage()
}

func usage() error {
	return fmt.Errorf("usage: aeris-stack apps SOURCE | aeris-stack assemble SOURCE APP OUT")
}
