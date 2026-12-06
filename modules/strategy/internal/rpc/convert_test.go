package rpc

import (
	"encoding/json"
	"testing"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
)

func TestInstanceProtoPopulatesBar(t *testing.T) {
	cases := []struct {
		name         string
		resolvedJSON json.RawMessage
		wantBar      string
	}{
		{
			name:         "populated from resolved_json",
			resolvedJSON: json.RawMessage(`{"bar":"5m","calendar":"crypto_24x7"}`),
			wantBar:      "5m",
		},
		{
			name:         "trimmed whitespace",
			resolvedJSON: json.RawMessage(`{"bar":" 1h "}`),
			wantBar:      "1h",
		},
		{
			name:         "empty object",
			resolvedJSON: json.RawMessage(`{}`),
			wantBar:      "",
		},
		{
			name:         "empty raw",
			resolvedJSON: nil,
			wantBar:      "",
		},
		{
			name:         "invalid json",
			resolvedJSON: json.RawMessage(`not-json`),
			wantBar:      "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pb := baseInstanceProto(store.Instance{InstanceID: "i1", ResolvedJSON: tc.resolvedJSON})
			if pb.GetBar() != tc.wantBar {
				t.Fatalf("baseInstanceProto().GetBar() = %q, want %q", pb.GetBar(), tc.wantBar)
			}
		})
	}
}
