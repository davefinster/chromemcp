package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"
)

// dumpOnSignal writes what the process is doing to the log at every
// SIGUSR1, and goes on running: what state reports (on the server, the
// calls in flight and the sessions), then every goroutine's stack with how
// long it has been waiting. It is for the moment something has stopped
// answering and nobody knows where: the stacks say where, which until now
// took a reproduction on another machine to find out.
//
//	kill -USR1 <pid>      (in the container: kill -USR1 1)
func dumpOnSignal(ctx context.Context, state func(io.Writer)) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1)
	defer signal.Stop(ch)
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-ch:
			writeDump(os.Stderr, n, state)
		}
	}
}

// dumpStateWait is how long a dump waits to be told the state.
var dumpStateWait = 2 * time.Second

// writeDump writes one dump in a single write, each of its lines marked
// with the dump's number, so that it can be picked out of a log that other
// lines were written to since.
func writeDump(w io.Writer, n int, state func(io.Writer)) {
	var body bytes.Buffer
	fmt.Fprintf(&body, "on SIGUSR1 at %s, pid %d, version %s\n", time.Now().UTC().Format(time.RFC3339), os.Getpid(), version)
	if state != nil {
		// What state asks may be the very thing that is stuck. The stacks
		// must come out all the same.
		done := make(chan []byte, 1)
		go func() {
			var b bytes.Buffer
			state(&b)
			done <- b.Bytes()
		}()
		select {
		case b := <-done:
			body.Write(b)
		case <-time.After(dumpStateWait):
			fmt.Fprintf(&body, "no answer in %s about the calls and sessions: what was asked for them is stuck too\n", dumpStateWait)
		}
	}
	body.WriteString("goroutines:\n")
	pprof.Lookup("goroutine").WriteTo(&body, 2)

	var out bytes.Buffer
	for _, line := range strings.Split(strings.TrimRight(body.String(), "\n"), "\n") {
		fmt.Fprintf(&out, "chromemcp: dump %d: %s\n", n, line)
	}
	fmt.Fprintf(&out, "chromemcp: dump %d: end\n", n)
	w.Write(out.Bytes())
}
