package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/MontFerret/ferretd/internal/runtimes"
	wireserver "github.com/MontFerret/wire/server"
)

// Exercise the same framed requests with native and hosted Sessions. Count Wire
// calls to distinguish paging the detached bindings from repeated FrameLocals.
func TestDAPScopeInspection(t *testing.T) {
	for _, runtimeName := range []string{"local", "application"} {
		for _, capability := range []string{"omitted", "false", "true"} {
			t.Run(runtimeName+"/"+capability, func(t *testing.T) {
				var config runtimes.Config
				var listings atomic.Int32

				if runtimeName == "application" {
					host := newWireFixture(t, 0, wireserver.WithUnaryInterceptors(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
						if strings.HasSuffix(info.FullMethod, "/FrameLocals") {
							listings.Add(1)
						}

						return next(ctx, req)
					}))
					config.Runtimes = []runtimes.DefinitionConfig{{Name: runtimeName, Provider: runtimes.ProviderWire, Endpoint: host.endpoint, Insecure: true}}
				}

				client := newFramedDAPClient(t, config)
				options := map[string]any{}

				if capability != "omitted" {
					options["supportsVariablePaging"] = capability == "true"
					options["supportsVariableType"] = capability == "true"
				}

				client.send("initialize", options)
				client.response("initialize", true)
				root := t.TempDir()
				names := make([]string, 105)
				params := make(map[string]any)
				for i := range names {
					name := fmt.Sprintf("arg%03d", i)
					params[name] = i
					names[i] = "@" + name
				}

				properties := map[string]any{"": 1, "0": 2, "雪": 3, "x.y": 4, " key ": 5}

				literal, err := json.Marshal(properties)
				if err != nil {
					t.Fatal(err)
				}

				writeSourceFile(t, root, "main.fql", "LET sample = "+string(literal)+"\nRETURN [sample,"+strings.Join(names, ",")+"]")
				client.send("launch", map[string]any{"cwd": root, "program": filepath.Join(root, "main.fql"), "runtimeName": runtimeName, "stopOnEntry": true, "parameters": params})
				client.event("initialized")
				client.send("configurationDone", map[string]any{})
				client.response("configurationDone", true)
				client.response("launch", true)
				client.event("stopped")

				client.send("stackTrace", map[string]int{"threadId": 1})
				var stack struct{ StackFrames []struct{ ID int } }
				decodeInspectionBody(t, client.response("stackTrace", true), &stack)
				frame := stack.StackFrames[0].ID

				var scopes struct {
					Scopes []struct {
						VariablesReference               int
						NamedVariables, IndexedVariables *int
					}
				}
				for range 2 {
					oldRef := 0

					if len(scopes.Scopes) > 0 {
						oldRef = scopes.Scopes[1].VariablesReference
					}

					client.send("scopes", map[string]int{"frameId": frame})
					decodeInspectionBody(t, client.response("scopes", true), &scopes)

					if len(scopes.Scopes) != 2 || scopes.Scopes[0].NamedVariables == nil || *scopes.Scopes[0].NamedVariables != 0 || scopes.Scopes[1].IndexedVariables == nil || *scopes.Scopes[1].IndexedVariables != 0 {
						t.Fatalf("scope counts = %+v", scopes.Scopes)
					}

					if oldRef > 0 && oldRef != scopes.Scopes[1].VariablesReference {
						t.Fatal("scope handle changed")
					}
				}

				scope := scopes.Scopes[1]
				if scope.NamedVariables == nil {
					t.Fatal("absent parameter count")
				}

				ref := scope.VariablesReference
				page := func(arguments map[string]any) []map[string]any {
					t.Helper()
					arguments["variablesReference"] = ref
					client.send("variables", arguments)
					var body struct{ Variables []map[string]any }
					decodeInspectionBody(t, client.response("variables", true), &body)

					return body.Variables
				}

				if got := page(map[string]any{"filter": "indexed"}); got == nil || len(got) != 0 {
					t.Fatalf("indexed scope = %v", got)
				}

				for _, fields := range []map[string]any{
					{"start": -1}, {"count": 1.5}, {"count": "1"}, {"start": nil}, {"filter": ""}, {"filter": "all"}, {"filter": nil}, {"start": uint64(1) << 32}, {"count": uint64(1) << 32}, {"variablesReference": int64(1) << 31}, {"variablesReference": 0}, {"variablesReference": -1},
				} {
					if _, exists := fields["variablesReference"]; !exists {
						fields["variablesReference"] = ref
					}

					client.send("variables", fields)
					client.response("variables", false)
				}

				rows := page(map[string]any{"filter": "named", "start": 100, "count": 2})

				if capability == "true" {
					if *scope.NamedVariables != 105 || len(rows) != 2 || rows[0]["name"] != names[100] || rows[1]["name"] != names[101] {
						t.Fatalf("direct page = %+v", rows)
					}

					for _, count := range []any{nil, 0} {
						args := map[string]any{"start": 102}

						if count != nil {
							args["count"] = count
						}

						if tail := page(args); len(tail) != 3 {
							t.Fatalf("tail = %v", tail)
						}
					}

					if beyond := page(map[string]any{"start": uint64(1)<<32 - 1, "count": uint64(1)<<32 - 1}); len(beyond) != 0 {
						t.Fatalf("beyond = %v", beyond)
					}
				} else {
					if *scope.NamedVariables != 2 || len(rows) != 2 || rows[1]["name"] != "[100–104]" || rows[1]["namedVariables"] != float64(5) || rows[1]["indexedVariables"] != float64(0) || rows[1]["evaluateName"] != nil {
						t.Fatalf("virtual ranges = %+v", rows)
					}

					repeat := page(map[string]any{})
					if repeat[1]["variablesReference"] != rows[1]["variablesReference"] {
						t.Fatal("range handle changed")
					}

					ref = int(rows[1]["variablesReference"].(float64))

					rows = page(map[string]any{"start": uint64(1)<<32 - 1, "count": 1})
					if len(rows) != 5 || rows[0]["name"] != names[100] {
						t.Fatalf("range = %+v", rows)
					}
				}

				if rows[0]["evaluateName"] != names[100] || (rows[0]["type"] != nil) != (capability == "true") || rows[0]["namedVariables"] != nil || rows[0]["presentationHint"] != nil {
					t.Fatalf("binding metadata = %+v", rows[0])
				}

				client.send("evaluate", map[string]any{"frameId": frame, "expression": rows[0]["evaluateName"]})
				var body map[string]any
				decodeInspectionBody(t, client.response("evaluate", true), &body)

				if body["result"] != "100" || (body["type"] != nil) != (capability == "true") {
					t.Fatalf("evaluation = %v", body)
				}

				client.send("next", map[string]int{"threadId": 1})
				client.response("next", true)
				client.event("stopped")

				if stale := page(map[string]any{}); stale == nil || len(stale) != 0 {
					t.Fatalf("late scope or range = %v", stale)
				}

				client.send("evaluate", map[string]any{"expression": "sample"})
				var object struct{ VariablesReference int }
				decodeInspectionBody(t, client.response("evaluate", true), &object)

				ref = object.VariablesReference
				if ref <= 0 {
					t.Fatal("small object has no reference")
				}

				nested := page(map[string]any{})
				if len(nested) != len(properties) {
					t.Fatalf("properties = %+v", nested)
				}

				for _, row := range nested {
					name, ok := row["name"].(string)
					if _, exists := properties[name]; !ok || !exists || row["evaluateName"] != nil || row["presentationHint"] != nil {
						t.Fatalf("property = %+v", row)
					}

					delete(properties, name)
				}

				if runtimeName == "application" && listings.Load() != 1 {
					t.Fatalf("FrameLocals calls = %d", listings.Load())
				}

				client.disconnect()
			})
		}
	}
}

func decodeInspectionBody(t *testing.T, response framedDAPMessage, dst any) {
	t.Helper()

	if err := json.Unmarshal(response.Body, dst); err != nil {
		t.Fatal(err)
	}
}

func TestDAPDisconnectInterruptsHostedScopeInspection(t *testing.T) {
	entered := make(chan struct{})
	host := newWireFixture(t, 0, wireserver.WithUnaryInterceptors(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if strings.HasSuffix(info.FullMethod, "/FrameLocals") {
			close(entered)
			<-ctx.Done()

			return nil, ctx.Err()
		}

		return next(ctx, req)
	}))
	client := newFramedDAPClient(t, runtimes.Config{Runtimes: []runtimes.DefinitionConfig{{Name: "app", Provider: runtimes.ProviderWire, Endpoint: host.endpoint, Insecure: true}}})
	root := t.TempDir()
	writeSourceFile(t, root, "main.fql", "RETURN 1")
	client.send("initialize", map[string]any{})
	client.response("initialize", true)
	client.send("launch", map[string]any{"cwd": root, "program": "main.fql", "runtimeName": "app", "stopOnEntry": true})
	client.event("initialized")
	client.send("configurationDone", map[string]any{})
	client.response("configurationDone", true)
	client.response("launch", true)
	client.event("stopped")
	client.send("stackTrace", map[string]int{"threadId": 1})
	var stack struct{ StackFrames []struct{ ID int } }
	decodeInspectionBody(t, client.response("stackTrace", true), &stack)
	client.send("scopes", map[string]int{"frameId": stack.StackFrames[0].ID})

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("host did not receive FrameLocals")
	}

	client.send("disconnect", map[string]any{})
	client.response("scopes", false)
	client.response("disconnect", true)
}
