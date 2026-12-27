// staging-probe is test-only. The signed fixture uses it in place of the
// candidate CLI to hold the updater inside its staged version check.
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 3 || os.Args[1] != "--no-color" || os.Args[2] != "version" {
		os.Exit(2)
	}
	conn, err := net.DialTimeout("tcp4", os.Getenv("METIQ_TEST_STAGE_ADDR"), 10*time.Second)
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "staged %d\n", os.Getpid()); err != nil {
		return
	}
	// The parent sends EOF only after it has reaped the interrupted updater.
	_, _ = io.Copy(io.Discard, conn)
}
