//go:build metiq_crash_test && unix

package main

import (
	"fmt"
	"os"
)

func init() {
	point := chatSubmitStage(os.Getenv("METIQ_TEST_CHAT_SUBMIT_CRASH"))
	if point == "" {
		return
	}
	ready := os.NewFile(3, "chat-submit-crash-barrier")
	daemonChatSubmitTestBarrier = func(stage chatSubmitStage) error {
		if stage != point {
			return nil
		}
		if _, err := fmt.Fprintln(ready, stage); err != nil {
			return err
		}
		select {} // The test supervisor terminates the process with SIGKILL.
	}
}
