package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
)

// writeRPCError keeps the status mapping but never echoes the agent's text.
func TestWriteRPCError_FixedMessagePerCode(t *testing.T) {
	const secret = "secret-agent-detail /home/someone/.config"
	cases := []struct {
		code   int
		status int
		msg    string
	}{
		{hub.RPCErrNotFound, http.StatusNotFound, "not found"},
		{hub.RPCErrAlreadyExists, http.StatusConflict, "already exists"},
		{hub.RPCErrInvalidArgument, http.StatusBadRequest, "invalid request"},
		{hub.RPCErrFailedPrecondition, http.StatusConflict, "request conflicts with current state"},
		{hub.RPCErrInternal, http.StatusInternalServerError, "agent request failed"},
	}
	for _, tc := range cases {
		callErr := &hub.CallError{RPCError: &hub.RPCError{Code: tc.code, Message: secret}}
		for _, err := range []error{callErr, fmt.Errorf("wrapped: %w", callErr)} {
			rw := httptest.NewRecorder()
			writeRPCError(rw, err)
			if rw.Code != tc.status {
				t.Errorf("rpc code %d: expected %d, got %d", tc.code, tc.status, rw.Code)
			}
			if strings.Contains(rw.Body.String(), "secret-agent-detail") {
				t.Errorf("rpc code %d: response leaks agent error text: %s", tc.code, rw.Body.String())
			}
			if msg := errorText(t, rw); msg != tc.msg {
				t.Errorf("rpc code %d: expected %q, got %q", tc.code, tc.msg, msg)
			}
		}
	}
}

func TestWriteRPCError_NonAgentErrors(t *testing.T) {
	cases := []struct {
		err    error
		status int
		msg    string
	}{
		{context.DeadlineExceeded, http.StatusGatewayTimeout, "agent timeout"},
		{errors.New("websocket closed: secret-agent-detail"), http.StatusBadGateway, "agent communication error"},
	}
	for _, tc := range cases {
		rw := httptest.NewRecorder()
		writeRPCError(rw, tc.err)
		if rw.Code != tc.status {
			t.Errorf("%v: expected %d, got %d", tc.err, tc.status, rw.Code)
		}
		if msg := errorText(t, rw); msg != tc.msg {
			t.Errorf("%v: expected %q, got %q", tc.err, tc.msg, msg)
		}
	}
}

// callAgent (used by every agent-proxying REST route) returns the generic
// message to the client and logs the agent's error text server-side.
func TestCallAgent_LogsAgentErrorAndReturnsGeneric(t *testing.T) {
	logs := captureSlog(t)
	const detail = "repo path /srv/secret-agent-detail not allowed"
	h, wsURL := newMessagingTestHub(t)
	connectFakeAgent(t, h, wsURL, "agent-a", map[string]hub.ProfileInfo{"cadence": {Type: "agent"}},
		func(string, json.RawMessage) (any, *hub.RPCError) {
			return nil, &hub.RPCError{Code: hub.RPCErrInvalidArgument, Message: detail}
		})
	agent, ok := h.Get("agent-a")
	if !ok {
		t.Fatal("agent-a not registered")
	}

	rw := httptest.NewRecorder()
	if _, err := callAgent(context.Background(), h, agent, "createSession", map[string]string{}, rw); err == nil {
		t.Fatal("expected callAgent to fail")
	}
	if rw.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", rw.Code)
	}
	if strings.Contains(rw.Body.String(), "secret-agent-detail") {
		t.Errorf("response leaks agent error text: %s", rw.Body.String())
	}
	if msg := errorText(t, rw); msg != "invalid request" {
		t.Errorf("expected %q, got %q", "invalid request", msg)
	}

	rec := findLogRecord(t, logs, "agent RPC failed")
	if rec["agent"] != "agent-a" || rec["method"] != "createSession" {
		t.Errorf("unexpected log attrs: %v", rec)
	}
	if e, _ := rec["error"].(string); !strings.Contains(e, detail) {
		t.Errorf("log error = %q, want it to contain %q", e, detail)
	}
	if code, _ := rec["rpc_code"].(float64); int(code) != hub.RPCErrInvalidArgument {
		t.Errorf("rpc_code = %v, want %d", rec["rpc_code"], hub.RPCErrInvalidArgument)
	}
}
