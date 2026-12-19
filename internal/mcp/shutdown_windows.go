//go:build windows

package mcp

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var (
	stopEventKernel32         = syscall.NewLazyDLL("kernel32.dll")
	stopEventCreateEventW     = stopEventKernel32.NewProc("CreateEventW")
	stopEventSetEvent         = stopEventKernel32.NewProc("SetEvent")
	stopEventWaitForSingleObj = stopEventKernel32.NewProc("WaitForSingleObject")
	stopEventCloseHandle      = stopEventKernel32.NewProc("CloseHandle")
)

// StopEventName is the per-process Windows named event stop-mnemos-http.ps1
// signals to request graceful HTTP shutdown without exposing an HTTP endpoint.
func StopEventName(pid int) string {
	return fmt.Sprintf(`Local\MnemosHttpStop_%d`, pid)
}

// watchStopTrigger creates the per-process named event and calls onSignal when
// another local process sets it. The returned cleanup releases the watcher.
func watchStopTrigger(ctx context.Context, onSignal func()) (func(), error) {
	name, err := syscall.UTF16PtrFromString(StopEventName(os.Getpid()))
	if err != nil {
		return func() {}, err
	}
	handle, _, errno := stopEventCreateEventW.Call(0, 1, 0, uintptr(unsafe.Pointer(name)))
	if handle == 0 {
		return func() {}, fmt.Errorf("create stop event %q: %w", StopEventName(os.Getpid()), errno)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		r, _, _ := stopEventWaitForSingleObj.Call(handle, 0xFFFFFFFF) // INFINITE
		if r == 0 {                                                   // WAIT_OBJECT_0
			onSignal()
		}
	}()
	cleanup := func() {
		stopEventSetEvent.Call(handle)
		<-finished
		stopEventCloseHandle.Call(handle)
	}
	return cleanup, nil
}
