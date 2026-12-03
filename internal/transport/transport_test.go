package transport

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestBaseURL(t *testing.T) {
	for _, bad := range []string{
		"", "ftp://h/r.git", "git@h:r.git", "ssh://git@h/r.git", "file:///srv/r", "http://",
		"https://u:p@h/r.git", "https://u@h/r.git", "https://h/r.git?x=1", "https://h/r.git#f", "https://h/r.git?",
	} {
		if got, err := BaseURL(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
	for in, want := range map[string]string{
		"https://h.example/r.git":        "https://h.example/r.git",
		"https://h.example/r.git/":       "https://h.example/r.git",
		"http://h.example:8080/a@b/r":    "http://h.example:8080/a@b/r",
		"https://h.example/lfs/info/lfs": "https://h.example/lfs/info/lfs",
	} {
		got, err := BaseURL(in)
		if err != nil || got != want {
			t.Errorf("BaseURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestBaseURLErrorOmitsTheURL(t *testing.T) {
	for _, in := range []string{"https://user:hunter2@h/r.git", "https://h/%zz?token=hunter2", "://hunter2"} {
		_, err := BaseURL(in)
		if err == nil {
			t.Fatalf("%q accepted", in)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error for %q contains the secret: %v", in, err)
		}
	}
}

func TestWithoutURL(t *testing.T) {
	cause := errors.New("dial failed")
	err := WithoutURL(&url.Error{Op: "Get", URL: "https://h/r?sig=hunter2", Err: cause})
	if !errors.Is(err, cause) || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("got %v", err)
	}
	if got := WithoutURL(cause); !errors.Is(got, cause) {
		t.Fatalf("got %v", got)
	}
}

func TestCredentialsDoNotPrint(t *testing.T) {
	c := Credentials{Username: "u", Password: "hunter2"}
	if s := fmt.Sprintf("%s %v %+v %#v", c, c, c, c); strings.Contains(s, "hunter2") || strings.Contains(s, "u}") {
		t.Fatalf("formatting leaks: %s", s)
	}
	if !(Credentials{}).IsZero() || c.IsZero() {
		t.Fatal("IsZero is wrong")
	}
	if got := (Credentials{}).String(); got != "Credentials{anonymous}" {
		t.Fatalf("got %q", got)
	}
}

func TestTimeoutsValidate(t *testing.T) {
	if err := DefaultTimeouts().Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Timeouts{{}, {Response: time.Second}, {Activity: time.Second}, {Response: -1, Activity: time.Second}} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"":                              0,
		"0":                             0,
		"120":                           2 * time.Minute,
		"-5":                            0,
		"soon":                          0,
		"1.5":                           0,
		"Fri, 02 Jan 2026 03:05:05 GMT": time.Minute,
		"Fri, 02 Jan 2026 03:04:05 GMT": 0,
		"Fri, 02 Jan 2026 02:04:05 GMT": 0,
	} {
		if got := retryAfter(value, now); got != want {
			t.Errorf("retryAfter(%q) = %s, want %s", value, got, want)
		}
	}
}

func TestStatusErrorFrom(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Status:     "401 Unauthorized",
		Header: http.Header{
			"Lfs-Authenticate": {`Basic realm="Git LFS"`},
			"Www-Authenticate": {`Basic realm="other"`},
			"Retry-After":      {"7"},
		},
		Body: io.NopCloser(strings.NewReader("{\"message\":\"Credentials\x00 needed\"}" + strings.Repeat("x", 1000))),
	}
	e := StatusErrorFrom("batch", resp)
	if e.Op != "batch" || e.StatusCode != http.StatusUnauthorized || e.RetryAfter != 7*time.Second {
		t.Fatalf("%+v", e)
	}
	if e.Challenge != `Basic realm="Git LFS"` {
		t.Fatalf("challenge %q", e.Challenge)
	}
	if len(e.Message) > 256 || !strings.HasPrefix(e.Message, `{"message":"Credentials? needed"}`) {
		t.Fatalf("message %q", e.Message)
	}
	if got := e.Error(); !strings.HasPrefix(got, `batch: server answered 401 Unauthorized (authentication: Basic realm="Git LFS"): {"message"`) {
		t.Fatalf("error text %q", got)
	}

	resp = &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Header: http.Header{"Www-Authenticate": {"Basic"}}, Body: http.NoBody}
	if e := StatusErrorFrom("fetch", resp); e.Challenge != "" || e.Message != "" || e.Error() != "fetch: server answered 404 Not Found" {
		t.Fatalf("%+v / %s", e, e.Error())
	}
}

func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"plain":            "plain",
		"  padded \n":      "padded",
		"a\tb\nc":          "a b c",
		"nul\x00esc\x1b[m": "nul?esc?[m",
		"caf\xc3\xa9":      "caf??",
	} {
		if got := Printable([]byte(in), 100); got != want {
			t.Errorf("Printable(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Printable([]byte("abcdef"), 3); got != "abc" {
		t.Errorf("limit: got %q", got)
	}
}
