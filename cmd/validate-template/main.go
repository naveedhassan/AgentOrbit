package main

import (
	"fmt"
	"os"

	"agentorbit/internal"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: validate-template <template-path>")
		os.Exit(1)
	}

	path := os.Args[1]
	errs := internal.ValidateTemplate(path)
	if len(errs) == 0 {
		fmt.Println("OK")
		os.Exit(0)
	}

	for _, err := range errs {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(1)
}
