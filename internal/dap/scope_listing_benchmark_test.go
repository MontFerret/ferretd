package dap

import (
	"bufio"
	"bytes"
	"testing"

	protocol "github.com/google/go-dap"

	"github.com/MontFerret/ferretd/internal/debug"
)

func BenchmarkDAPRepeatedScopes(b *testing.B) {
	server, _ := benchmarkBreakpointServer(b)
	id := server.owned.debug

	watch, err := server.backend.(*localBackend).debugs.WatchSession(b.Context(), id)
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(watch.Cancel)

	if _, err := server.backend.(*localBackend).debugs.StartSession(b.Context(), id); err != nil {
		b.Fatal(err)
	}

	for event := range watch.Events {
		if event.Snapshot.State == debug.StateStopped {
			break
		}
	}

	server.configured = true
	output := new(bytes.Buffer)
	server.writer = output

	stack := &protocol.StackTraceRequest{Request: protocol.Request{Command: "stackTrace"}, Arguments: protocol.StackTraceArguments{ThreadId: threadID}}
	if err := server.handleStackTrace(b.Context(), stack); err != nil {
		b.Fatal(err)
	}

	msg, err := protocol.ReadProtocolMessage(bufio.NewReader(output))
	if err != nil {
		b.Fatal(err)
	}

	frame := msg.(*protocol.StackTraceResponse).Body.StackFrames[0].Id
	request := &protocol.ScopesRequest{Request: protocol.Request{Command: "scopes"}, Arguments: protocol.ScopesArguments{FrameId: frame}}
	b.ReportAllocs()
	for b.Loop() {
		output.Reset()

		if err := server.handleScopes(b.Context(), request); err != nil {
			b.Fatal(err)
		}
	}
}
