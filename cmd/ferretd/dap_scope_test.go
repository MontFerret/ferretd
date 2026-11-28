package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"time"

	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/MontFerret/ferret/v2/uapi"
	"github.com/MontFerret/ferretd/internal/runtimes"
	wireserver "github.com/MontFerret/wire/server"

	protocol "github.com/google/go-dap"
)

func TestDAPProcessScopePage(t *testing.T) {
	client := newDAPProcessClient(t, buildDAPProcess(t))
	root := t.TempDir()

	program := filepath.Join(root, "params.fql")
	if err := os.WriteFile(program, []byte("RETURN [@left, @right]"), 0o600); err != nil {
		t.Fatal(err)
	}

	client.send("initialize", map[string]bool{"supportsVariablePaging": true, "supportsVariableType": true})
	client.response("initialize")
	client.send("launch", map[string]any{"program": program, "stopOnEntry": true, "parameters": map[string]int{"left": 1, "right": 2}})
	client.event("initialized")
	client.send("configurationDone", map[string]any{})
	client.response("configurationDone")
	client.response("launch")
	client.event("stopped")
	client.send("stackTrace", map[string]int{"threadId": 1})
	var stack protocol.StackTraceResponseBody

	if err := json.Unmarshal(client.response("stackTrace").Body, &stack); err != nil {
		t.Fatal(err)
	}

	client.send("scopes", map[string]int{"frameId": stack.StackFrames[0].Id})
	var scopes protocol.ScopesResponseBody

	if err := json.Unmarshal(client.response("scopes").Body, &scopes); err != nil {
		t.Fatal(err)
	}

	ref := scopes.Scopes[1].VariablesReference
	client.send("variables", map[string]any{"variablesReference": ref, "count": false})

	if reply := client.read(); reply.Type != "response" || reply.Command != "variables" || reply.Success {
		t.Fatalf("malformed range = %+v", reply)
	}

	client.send("variables", map[string]any{"variablesReference": ref, "filter": "named", "start": 1, "count": 0})
	var body protocol.VariablesResponseBody

	if err := json.Unmarshal(client.response("variables").Body, &body); err != nil {
		t.Fatal(err)
	}

	if len(body.Variables) != 1 || body.Variables[0].Name != "@right" || body.Variables[0].EvaluateName != "@right" || body.Variables[0].Type != "Float" {
		t.Fatalf("scope page = %+v", body)
	}

	client.disconnect()
}

func TestDAPProcessRuntimePage(t *testing.T) {
	binary := buildDAPProcess(t)
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			var args []string

			if mode == "wire" {
				host, err := uapi.New(runtimes.NativeVersion)
				if err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() {
					if err := host.Close(); err != nil {
						t.Error(err)
					}
				})

				srv, err := wireserver.New(host)
				if err != nil {
					t.Fatal(err)
				}

				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}

				done := make(chan error, 1)
				go func() { done <- srv.Serve(t.Context(), listener) }()
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()

					if err := srv.Shutdown(ctx); err != nil {
						t.Error(err)
					}

					if err := <-done; err != nil {
						t.Error(err)
					}
				})
				config := writeRuntimeConfig(t, fmt.Sprintf(`{"defaultRuntime":"app","runtimes":[{"name":"app","provider":"wire","endpoint":"tcp://%s","insecure":true}]}`, listener.Addr()))
				args = []string{"--runtime-config", config}
			}

			c := newDAPProcessClient(t, binary, args...)
			root := t.TempDir()

			path := filepath.Join(root, "runtime.fql")
			if err := os.WriteFile(path, []byte("RETURN @items"), 0600); err != nil {
				t.Fatal(err)
			}

			c.send("initialize", map[string]any{"supportsVariablePaging": true})
			c.response("initialize")
			c.send("launch", map[string]any{"program": path, "stopOnEntry": true, "parameters": map[string]any{"items": []int{2, 3, 5, 7}}})
			c.event("initialized")
			c.send("configurationDone", map[string]any{})
			c.response("configurationDone")

			launch := c.response("launch")
			if mode == "wire" && !bytes.Contains(launch.Body, []byte(`"app"`)) {
				t.Fatalf("selected runtime: %s", launch.Body)
			}

			c.event("stopped")
			c.send("evaluate", map[string]any{"context": "hover", "expression": "@items"})

			var value protocol.EvaluateResponseBody
			if err := json.Unmarshal(c.response("evaluate").Body, &value); err != nil || value.IndexedVariables != 4 || value.VariablesReference <= 0 {
				t.Fatalf("hover = %+v, %v", value, err)
			}

			c.send("variables", map[string]any{"variablesReference": value.VariablesReference, "filter": "indexed", "start": 2, "count": 0})

			var rows protocol.VariablesResponseBody
			if err := json.Unmarshal(c.response("variables").Body, &rows); err != nil || len(rows.Variables) != 2 || rows.Variables[0].Name != "2" || rows.Variables[1].Value != "7" {
				t.Fatalf("page = %+v, %v", rows, err)
			}

			c.disconnect()
		})
	}
}
