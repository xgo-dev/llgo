/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package session

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDebugServerSingleClientTransport(t *testing.T) {
	t.Setenv("LLGO_DEBUG_TRANSPORT_HELPER", "1")
	for _, stdio := range []bool{false, true} {
		name := "single-client TCP"
		if stdio {
			name = "stdio"
		}
		t.Run(name, func(t *testing.T) {
			transport := "stdio"
			address := ""
			if !stdio {
				port, err := FreeTCPPort()
				if err != nil {
					t.Fatal(err)
				}
				transport = strconv.Itoa(port)
				address = "127.0.0.1:" + transport
			}
			server, err := StartServer(ServerPlan{
				Command: []string{os.Args[0], "-test.run=^TestDebugTransportHelper$", "--", transport},
				Address: address,
				Stdio:   stdio,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(server.Stop)
			if other, err := net.Listen("tcp", server.Address()); err == nil {
				_ = other.Close()
				t.Fatal("debugger port was released before the debugger connected")
			}
			client, err := net.DialTimeout("tcp", server.Address(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			_ = client.SetDeadline(time.Now().Add(3 * time.Second))
			packet := []byte("$qSupported#37")
			if _, err := client.Write(packet); err != nil {
				t.Fatal(err)
			}
			response := make([]byte, len(packet))
			if _, err := io.ReadFull(client, response); err != nil {
				t.Fatalf("first stub connection did not reach the debugger: %v%s", err, server.logSuffix())
			}
			if !bytes.Equal(response, packet) {
				t.Fatalf("transport changed RSP bytes: %q", response)
			}
			server.Stop()
			select {
			case <-server.relay.done:
			case <-time.After(time.Second):
				t.Fatal("relay goroutine survived server cleanup")
			}
		})
	}
}

func TestDebugServerStdioCleanupBeforeAttach(t *testing.T) {
	t.Setenv("LLGO_DEBUG_TRANSPORT_HELPER", "1")
	server, err := StartServer(ServerPlan{
		Command: []string{os.Args[0], "-test.run=^TestDebugTransportHelper$", "--", "stdio"},
		Stdio:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Stop()
	select {
	case <-server.relay.done:
	case <-time.After(time.Second):
		t.Fatal("unattached relay was not stopped")
	}
}

func TestDebugServerFailureIncludesOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX shell")
	}
	serverPath := filepath.Join(t.TempDir(), "failing-server")
	if err := os.WriteFile(serverPath, []byte("#!/bin/sh\necho 'server startup failed' >&2\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	port, err := FreeTCPPort()
	if err != nil {
		t.Fatal(err)
	}
	_, err = StartServer(ServerPlan{
		Command: []string{serverPath},
		Address: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
	})
	if err == nil || !strings.Contains(err.Error(), "server startup failed") {
		t.Fatalf("StartServer() error = %v", err)
	}
}

func TestDebugTransportHelper(t *testing.T) {
	if os.Getenv("LLGO_DEBUG_TRANSPORT_HELPER") != "1" {
		return
	}
	transport := os.Args[len(os.Args)-1]
	if transport == "stdio" {
		_, _ = io.Copy(os.Stdout, os.Stdin)
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+transport)
	if err != nil {
		t.Fatal(err)
	}
	client, err := listener.Accept()
	_ = listener.Close() // The stub permits exactly one connection.
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, _ = io.Copy(client, client)
}
