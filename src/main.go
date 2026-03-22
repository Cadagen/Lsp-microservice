package main

import (
	"cadagen/microservices/lsp/src/lsp"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	projectRoot, _ := filepath.Abs(os.Args[1])
	file, _ := filepath.Abs(os.Args[2])
	symbolArg := os.Args[3]
	newName := os.Args[4]

	client, err := lsp.NewClient(projectRoot, lsp.GoConfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to start language server: %v\n", err)
		os.Exit(1)
	}

	defer client.Close()

	line, col, err := resolvePosition(client, file, symbolArg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	err = client.RenameSymbol(file, line, col, newName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	/*for _, r := range refs {
		rel, _ := filepath.Rel(projectRoot, r.File)
		fmt.Printf("%s:%d:%d\n", rel, r.Line+1, r.Col+1)
	}*/
}

func resolvePosition(client *lsp.Client, file, arg string) (int, int, error) {
	if parts := strings.SplitN(arg, ":", 2); len(parts) == 2 {
		line, err1 := strconv.Atoi(parts[0])
		col, err2 := strconv.Atoi(parts[1])
		if err1 == nil && err2 == nil {
			return line - 1, col - 1, nil
		}
	}

	return client.FindSymbolPosition(file, arg)
}
