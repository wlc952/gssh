package main

import (
	"net"
	"testing"
	"time"

	"gssh/internal/protocol"
	"gssh/pkg/imsg"
)

func TestSendRequestOnConnDeadlineBehavior(t *testing.T) {
	tests := []struct {
		name     string
		deadline time.Duration
		wantErr  bool
	}{
		{name: "no deadline", deadline: 0},
		{name: "deadline expires", deadline: 20 * time.Millisecond, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			serverDone := make(chan error, 1)
			go func() {
				if _, err := imsg.ReadMessage(serverConn); err != nil {
					serverDone <- err
					return
				}
				time.Sleep(100 * time.Millisecond)
				serverDone <- imsg.WriteMessage(serverConn, imsg.NewImsg(protocol.MsgResult, []byte("ok")))
			}()

			result, err := sendRequestOnConn(clientConn, protocol.MsgPing, nil, tt.deadline)
			clientConn.Close()
			serverConn.Close()
			<-serverDone

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected request deadline error")
				}
				return
			}
			if err != nil {
				t.Fatalf("sendRequestOnConn failed: %v", err)
			}
			if string(result) != "ok" {
				t.Fatalf("result = %q, want %q", result, "ok")
			}
		})
	}
}
