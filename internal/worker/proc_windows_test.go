// SPDX-License-Identifier: Apache-2.0
//go:build windows

package worker

import (
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

func TestJobHandleConcurrentTerminationAndCleanup(t *testing.T) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := &jobHandleGuard{job: job}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if err := g.terminate(); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := g.close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if g.job != 0 {
		t.Fatal("job handle retained after cleanup")
	}
}
