package relay

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestDecodeStrictRejectsTrailingTokens(t *testing.T) {
	validCases := []struct {
		name string
		raw  string
		want Open
	}{
		{"compact", `{"host_id":"factor","port":11428}`, Open{HostID: "factor", Port: 11428}},
		{"trailing whitespace", "{\"host_id\":\"factor\",\"port\":11428} \n\t ", Open{HostID: "factor", Port: 11428}},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			var got Open
			if err := Decode([]byte(tc.raw), &got); err != nil {
				t.Fatalf("Decode(%q) error = %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("Decode(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"trailing closing brace", `{"host_id":"factor","port":11428}}`},
		{"trailing closing bracket", `{"host_id":"factor","port":11428}]`},
		{"trailing whitespace and closing brace", `{"host_id":"factor","port":11428} }`},
		{"trailing whitespace and closing bracket", `{"host_id":"factor","port":11428} ]`},
		{"second object", `{"host_id":"factor","port":11428}{}`},
		{"trailing null", `{"host_id":"factor","port":11428} null`},
		{"trailing garbage", `{"host_id":"factor","port":11428} extra`},
		{"unknown field", `{"host_id":"factor","port":11428,"extra":1}`},
		{"empty", ``},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			var got Open
			if err := Decode([]byte(tc.raw), &got); err == nil {
				t.Fatalf("Decode(%q) succeeded with %+v, want error", tc.raw, got)
			}
		})
	}
}

func TestReadFrameRejectsTrailingDelimiter(t *testing.T) {
	for _, payload := range []string{`{"port":11428}}`, `{"port":11428}]`} {
		var buf bytes.Buffer
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(payload)))
		buf.Write(size[:])
		buf.WriteString(payload)
		var got Stream
		if err := ReadFrame(&buf, &got); err == nil {
			t.Fatalf("ReadFrame(%q) succeeded with %+v, want error", payload, got)
		}
	}
}
