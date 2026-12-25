// Run from the repository root: go run ./internal/gateway/protocol/contract/cmd/desktop-features
package main

import (
	"log"
	"os"
	"path/filepath"

	"metiq/internal/gateway/protocol/contract"
)

func main() {
	files, err := contract.Outputs(".")
	if err != nil {
		log.Fatal(err)
	}
	for path, data := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0644); err != nil {
			log.Fatal(err)
		}
	}
}
