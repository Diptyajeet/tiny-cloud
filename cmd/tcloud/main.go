// Command tcloud is the server, the proxy, the node agent and the CLI.
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 {
		if code, ok := hiddenCommand(os.Args[1], os.Args[2:]); ok {
			os.Exit(code)
		}
	}
	fmt.Fprintln(os.Stderr, "tcloud: not implemented yet")
	os.Exit(2)
}
