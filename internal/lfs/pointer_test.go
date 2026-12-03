package lfs

import (
	"errors"
	"strings"
	"testing"
)

const specOID = "4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393"

func TestParsePointerSpecExamples(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		version string
	}{
		{"v1 example from the specification", "version https://git-lfs.github.com/spec/v1\noid sha256:" + specOID + "\nsize 12345\n", VersionV1},
		{"pre-release example from the specification", "version https://hawser.github.com/spec/v1\noid sha256:" + specOID + "\nsize 12345\n", VersionHawser},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := ParsePointer([]byte(tt.data))
			if err != nil {
				t.Fatal(err)
			}
			if p.Version != tt.version || p.OID != specOID || p.Size != 12345 || len(p.Extra) != 0 {
				t.Fatalf("unexpected pointer %+v", p)
			}
			if !LooksLikePointer([]byte(tt.data)) {
				t.Fatal("LooksLikePointer must accept a valid pointer")
			}
		})
	}
}

func TestParsePointerKeepsExtensionKeysInOrder(t *testing.T) {
	data := "version https://git-lfs.github.com/spec/v1\next-0-foo sha256:" + specOID + "\noid sha256:" + specOID + "\nsize 0\nzzz last\n"
	p, err := ParsePointer([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if p.Size != 0 || len(p.Extra) != 2 || p.Extra[0].Key != "ext-0-foo" || p.Extra[1] != (KeyValue{"zzz", "last"}) {
		t.Fatalf("unexpected pointer %+v", p)
	}
}

func TestParsePointerRejects(t *testing.T) {
	const v1 = "version https://git-lfs.github.com/spec/v1\n"
	oid := "oid sha256:" + specOID + "\n"
	tests := []struct {
		name string
		data string
		want string
	}{
		{"empty", "", "empty content"},
		{"no trailing newline", v1 + oid + "size 1", "trailing newline"},
		{"not utf-8", v1 + oid + "size 1\next \xff\n", "UTF-8"},
		{"too large", v1 + oid + "size 1\next-0-x " + strings.Repeat("a", 1024) + "\n", "fewer than 1024"},
		{"exactly 1024 bytes", v1 + oid + "size 1\next-0-x " + strings.Repeat("a", 1024-len(v1)-len(oid)-len("size 1\next-0-x \n")) + "\n", "fewer than 1024"},
		{"version not first", oid + v1 + "size 1\n", "first key must be version"},
		{"unknown version", "version https://git-lfs.github.com/spec/v2\n" + oid + "size 1\n", "unsupported version"},
		{"duplicate version", v1 + "version " + VersionV1 + "\n" + oid + "size 1\n", "duplicate version"},
		{"uppercase key", v1 + oid + "Size 1\n", "outside [a-z0-9.-]"},
		{"double space", v1 + "oid  sha256:" + specOID + "\nsize 1\n", "single space"},
		{"empty value", v1 + oid + "size \n", "non-empty"},
		{"no separator", v1 + oid + "size\n", "separator"},
		{"carriage return", v1 + "oid sha256:" + specOID + "\r\nsize 1\n", "carriage return"},
		{"keys unsorted", v1 + "size 1\n" + oid, "ascending"},
		{"duplicate key", v1 + oid + oid + "size 1\n", "ascending"},
		{"missing oid", v1 + "size 1\n", "missing oid"},
		{"missing size", v1 + oid, "missing size"},
		{"oid without method", v1 + "oid " + specOID + "\nsize 1\n", "sha256:"},
		{"oid other method", v1 + "oid sha1:" + specOID[:40] + "\nsize 1\n", "sha256:"},
		{"oid space instead of colon (spec's mismatch example)", v1 + "oid sha256 " + specOID + "\nsize 12345\n", "sha256:"},
		{"oid short", v1 + "oid sha256:abcd\nsize 1\n", "want 64"},
		{"oid uppercase", v1 + "oid sha256:" + strings.ToUpper(specOID) + "\nsize 1\n", "lower-case"},
		{"size negative", v1 + oid + "size -1\n", "non-negative"},
		{"size plus", v1 + oid + "size +1\n", "non-negative"},
		{"size leading zero", v1 + oid + "size 01\n", "leading zeros"},
		{"size overflow", v1 + oid + "size 99999999999999999999\n", "value out of range"},
		{"size text", v1 + oid + "size 12k\n", "non-negative"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParsePointer([]byte(tt.data))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !errors.Is(err, ErrInvalidPointer) {
				t.Fatalf("error does not wrap ErrInvalidPointer: %v", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %q does not contain %q", err, tt.want)
			}
		})
	}
}

func TestLooksLikePointer(t *testing.T) {
	tests := []struct {
		name string
		data string
		want bool
	}{
		{"empty", "", false},
		{"v1 first line", "version https://git-lfs.github.com/spec/v1\nrest", true},
		{"future spec version is still a candidate", "version https://git-lfs.github.com/spec/v2\nrest", true},
		{"hawser", "version https://hawser.github.com/spec/v1\n", true},
		{"unrelated version file", "version 1.2.3\n", false},
		{"plain text", "hello\n", false},
		{"binary", "\x00\x01\x02", false},
		{"too large", "version https://git-lfs.github.com/spec/v1\n" + strings.Repeat("a", 1024), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LooksLikePointer([]byte(tt.data)); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}
