package lfs

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ziad-hsn/gitlfs-csi/internal/transport"
)

var (
	oidA = strings.Repeat("a", 64)
	oidB = strings.Repeat("b", 64)
	oidC = strings.Repeat("c", 64)
)

func TestNewClient(t *testing.T) {
	for _, bad := range []string{"", "ssh://h/lfs", "https://u:p@h/lfs", "https://h/lfs?x=1", "https:///lfs"} {
		if _, err := NewClient(bad, transport.Credentials{}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	c, err := NewClient("https://lfs.example.test/repo/info/lfs/", transport.Credentials{})
	if err != nil || c.endpoint != "https://lfs.example.test/repo/info/lfs" || c.batchSize != DefaultBatchSize {
		t.Fatalf("%+v, %v", c, err)
	}
	for name, opt := range map[string]Option{"batch size": WithBatchSize(0), "concurrency": WithConcurrency(0), "attempts": WithAttempts(0)} {
		if _, err := NewClient("https://lfs.example.test/x", transport.Credentials{}, opt); err == nil {
			t.Errorf("%s 0 accepted", name)
		}
	}
}

func TestEncodeBatchRequest(t *testing.T) {
	got, err := encodeBatchRequest([]Object{{OID: oidA, Size: 12}, {OID: oidB, Size: 0}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"operation":"download","transfers":["basic"],"objects":[{"oid":"` + oidA + `","size":12},{"oid":"` + oidB + `","size":0}],"hash_algo":"sha256"}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestValidateObjects(t *testing.T) {
	if err := validateObjects([]Object{{OID: oidA, Size: 1}, {OID: oidB, Size: 0}}); err != nil {
		t.Fatal(err)
	}
	if err := validateObjects(nil); err != nil {
		t.Fatal(err)
	}
	for name, objects := range map[string][]Object{
		"short id":      {{OID: "abc", Size: 1}},
		"upper case":    {{OID: strings.Repeat("A", 64), Size: 1}},
		"with prefix":   {{OID: "sha256:" + oidA[:57], Size: 1}},
		"negative size": {{OID: oidA, Size: -1}},
		"listed twice":  {{OID: oidA, Size: 1}, {OID: oidA, Size: 1}},
	} {
		if err := validateObjects(objects); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// object renders one entry of a batch response.
func object(oid string, size int64, rest string) string {
	return fmt.Sprintf(`{"oid":%q,"size":%d,%s}`, oid, size, rest)
}

func download(href, extra string) string {
	if extra != "" {
		extra = "," + extra
	}
	return fmt.Sprintf(`"actions":{"download":{"href":%q%s}}`, href, extra)
}

func TestParseBatchResponse(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	requested := []Object{{OID: oidA, Size: 10}, {OID: oidB, Size: 20}}
	a := object(oidA, 10, download("https://dl.example.test/a", `"header":{"Authorization":"Basic eA=="},"expires_in":60`))
	b := object(oidB, 20, `"authenticated":true,`+download("https://dl.example.test/b?sig=hunter2", `"expires_at":"2026-01-02T04:00:00Z"`))

	t.Run("actions come back in request order", func(t *testing.T) {
		raw := `{"transfer":"basic","hash_algo":"sha256","objects":[` + b + `,` + a + `]}`
		got, err := parseBatchResponse([]byte(raw), requested, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].OID != oidA || got[1].OID != oidB {
			t.Fatalf("%+v", got)
		}
		if got[0].Href != "https://dl.example.test/a" || got[0].Header["Authorization"] != "Basic eA==" || got[0].Authenticated || !got[0].Expires.Equal(now.Add(time.Minute)) {
			t.Fatalf("first: %+v", got[0])
		}
		if got[1].Size != 20 || !got[1].Authenticated || !got[1].Expires.Equal(time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)) {
			t.Fatalf("second: %+v", got[1])
		}
	})
	t.Run("transfer and hash_algo may be omitted, expiry may be absent", func(t *testing.T) {
		raw := `{"objects":[` + object(oidA, 10, download("http://dl.example.test/a", "")) + `]}`
		got, err := parseBatchResponse([]byte(raw), requested[:1], now)
		if err != nil || len(got) != 1 || !got[0].Expires.IsZero() {
			t.Fatalf("%+v, %v", got, err)
		}
	})
	t.Run("expires_in wins over expires_at and may be negative", func(t *testing.T) {
		raw := `{"objects":[` + object(oidA, 10, download("https://dl.example.test/a", `"expires_in":-5,"expires_at":"2030-01-01T00:00:00Z"`)) + `]}`
		got, err := parseBatchResponse([]byte(raw), requested[:1], now)
		if err != nil || !got[0].Expires.Equal(now.Add(-5*time.Second)) {
			t.Fatalf("%+v, %v", got, err)
		}
	})
	t.Run("a refused object is an ObjectError", func(t *testing.T) {
		raw := `{"objects":[` + a + `,` + object(oidB, 20, `"error":{"code":404,"message":"Object does\u0000 not exist"}`) + `]}`
		_, err := parseBatchResponse([]byte(raw), requested, now)
		var oe *ObjectError
		if !errors.As(err, &oe) || oe.OID != oidB || oe.Code != 404 || oe.Message != "Object does? not exist" {
			t.Fatalf("got %v", err)
		}
		if errors.Is(err, ErrProtocol) {
			t.Fatal("a refusal is not a protocol violation")
		}
	})

	violations := map[string]string{
		"not JSON":                `<html>`,
		"other transfer":          `{"transfer":"tus","objects":[` + a + `,` + b + `]}`,
		"other hash algorithm":    `{"hash_algo":"sha512","objects":[` + a + `,` + b + `]}`,
		"object not requested":    `{"objects":[` + a + `,` + b + `,` + object(oidC, 1, download("https://dl.example.test/c", "")) + `]}`,
		"object named twice":      `{"objects":[` + a + `,` + a + `,` + b + `]}`,
		"object missing":          `{"objects":[` + a + `]}`,
		"no objects":              `{}`,
		"size differs":            `{"objects":[` + a + `,` + object(oidB, 21, download("https://dl.example.test/b", "")) + `]}`,
		"no action and no error":  `{"objects":[` + a + `,` + object(oidB, 20, `"authenticated":true`) + `]}`,
		"only an upload action":   `{"objects":[` + a + `,` + object(oidB, 20, `"actions":{"upload":{"href":"https://dl.example.test/b"}}`) + `]}`,
		"href empty":              `{"objects":[` + a + `,` + object(oidB, 20, download("", "")) + `]}`,
		"href relative":           `{"objects":[` + a + `,` + object(oidB, 20, download("/objects/b?sig=hunter2", "")) + `]}`,
		"href other scheme":       `{"objects":[` + a + `,` + object(oidB, 20, download("ftp://dl.example.test/b?sig=hunter2", "")) + `]}`,
		"href does not parse":     `{"objects":[` + a + `,` + object(oidB, 20, download("https://dl.example.test/%zz?sig=hunter2", "")) + `]}`,
		"expires_at malformed":    `{"objects":[` + a + `,` + object(oidB, 20, download("https://dl.example.test/b", `"expires_at":"tomorrow"`)) + `]}`,
		"expires_in out of range": `{"objects":[` + a + `,` + object(oidB, 20, download("https://dl.example.test/b", `"expires_in":2147483648`)) + `]}`,
	}
	for name, raw := range violations {
		t.Run(name, func(t *testing.T) {
			got, err := parseBatchResponse([]byte(raw), requested, now)
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("got %+v, %v; want a protocol error", got, err)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("error contains the signed part of the URL: %v", err)
			}
		})
	}
}
