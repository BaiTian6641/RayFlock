// SPDX-License-Identifier: Apache-2.0
package worker

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestImmediateUserYield(t *testing.T) {
	if os.Getenv("RF_YIELD_CHILD") == "1" {
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ready")
		time.Sleep(20 * time.Second)
		return
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cmd := exec.Command(os.Args[0], "-test.run=^TestImmediateUserYield$")
	cmd.Env = append(os.Environ(), "RF_YIELD_CHILD=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	sp, err := StartSupervisedCommand(ctx, cmd, ProcessSupervisionOpts{GraceTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child startup: %v %q", err, line)
	}
	rt := &runningTask{cancel: cancel}
	start := time.Now()
	rt.stop(protocol.ErrClassUserYield, true, "user returned")
	if err := sp.Wait(); err == nil {
		t.Fatal("child was not killed")
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("immediate yield took %v", elapsed)
	}
}
