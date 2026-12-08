package cmd

import (
	"encoding/json"
	"testing"
)

func TestParseRPCAccount(t *testing.T) {
	for _, tc := range []struct {
		params  string
		id      int64
		named   bool
		wantErr bool
	}{
		{`{"box_kind":"imbox"}`, 0, false, false},
		{``, 0, false, false},
		{`null`, 0, false, false},
		{`[1,2]`, 0, false, false},
		{`{"account_id":null}`, 0, false, false},
		{`{"account_id":830904}`, 830904, true, false},
		{`{"account_id":"830904"}`, 830904, true, false},
		{`{"account_id":"all"}`, 0, true, false},
		{`{"account_id":0}`, 0, true, false},
		{`{"account_id":"Omarchy"}`, 0, false, true},
		{`{"account_id":-4}`, 0, false, true},
	} {
		id, named, err := parseRPCAccount(json.RawMessage(tc.params))
		if (err != nil) != tc.wantErr || id != tc.id || named != tc.named {
			t.Errorf("parseRPCAccount(%s) = %d, %v, %v; want %d, %v, error %v", tc.params, id, named, err, tc.id, tc.named, tc.wantErr)
		}
	}
}
