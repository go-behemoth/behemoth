package models

import (
	"reflect"
	"testing"
	"time"
)

// A SecretVersion comes back as it went in, with an empty Fingerprint and a
// nil RetiredAt stored as NULL. The version reads from each integer type
// the adapters return.
func TestSecretVersionRoundTrip(t *testing.T) {
	recorded := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	retired := recorded.Add(24 * time.Hour)
	for _, in := range []*SecretVersion{
		{Version: 2, RecordedAt: recorded},
		{Version: 1, Fingerprint: "f1", RecordedAt: recorded, RetiredAt: &retired},
	} {
		row, err := in.ToMap()
		if err != nil {
			t.Fatal(err)
		}
		if in.RetiredAt == nil && row[SecretVersionRetiredAt] != nil {
			t.Errorf("a nil RetiredAt must be stored as NULL: %v", row)
		}
		if in.Fingerprint == "" && row[SecretVersionFingerprint] != nil {
			t.Errorf("an empty Fingerprint must be stored as NULL: %v", row)
		}
		out := &SecretVersion{Fingerprint: "old", RetiredAt: &retired}
		if err := out.FromMap(row); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(in, out) {
			t.Errorf("round trip:\n got  %+v\n want %+v", out, in)
		}
	}
	for _, version := range []any{int64(3), int32(3), 3} {
		out := &SecretVersion{}
		if err := out.FromMap(map[string]any{SecretVersionVersion: version}); err != nil {
			t.Fatal(err)
		}
		if out.Version != 3 {
			t.Errorf("version %T(3) read as %d", version, out.Version)
		}
	}
}
