// Command validate-factory checks an Open Factory Spec 0.2.0 factory tree
// (a directory or a .zip) and prints "OK" or one problem per line as
// path:line: message.
package main

import (
	"fmt"
	"os"
	"strings"

	"agentorbit/internal/factory"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: validate-factory <factory-dir|factory.zip>")
		os.Exit(2)
	}
	src := os.Args[1]
	files, err := read(src)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_, problems := factory.Parse(files)
	if len(problems) == 0 {
		fmt.Println("OK")
		return
	}
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, p.String())
	}
	os.Exit(1)
}

func read(src string) (map[string][]byte, error) {
	st, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return factory.ReadDir(src)
	}
	if !strings.HasSuffix(strings.ToLower(src), ".zip") {
		return nil, fmt.Errorf("%s: expected a directory or a .zip file", src)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return nil, err
	}
	return factory.ReadZip(b)
}
