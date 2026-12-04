package askpass

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	// A socket path has to be short.
	dir, err := os.MkdirTemp("", "ap")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s, err := Listen(filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// ask runs the askpass program's side against the server, as git would with this id.
func ask(t *testing.T, s *Server, id, prompt string) (string, error) {
	t.Helper()
	t.Setenv(EnvSocket, s.path)
	t.Setenv(EnvID, id)
	var out bytes.Buffer
	err := Ask(prompt, &out)
	return out.String(), err
}

// The questions are the ones git 2.53 and git-lfs 3.7 were seen to ask.
func TestAnswers(t *testing.T) {
	s := testServer(t)
	id, err := s.Add(Credential{Username: "reader", Password: "the-token", Servers: []string{"https://git.example.test", "http://127.0.0.1:3900"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		prompt, want string
	}{
		{"Username for 'https://git.example.test': ", "reader\n"},
		{"Password for 'https://reader@git.example.test': ", "the-token\n"},
		{`Username for "https://git.example.test"`, "reader\n"},
		{`Password for "https://reader@git.example.test"`, "the-token\n"},
		{"Password for 'http://reader@127.0.0.1:3900': ", "the-token\n"},
		{"Password for 'https://reader@GIT.example.test': ", "the-token\n"},
		{"Password for 'https://reader@git.example.test/team/repo.git': ", "the-token\n"},
	} {
		got, err := ask(t, s, id, tc.prompt)
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q, %v", tc.prompt, got, err)
		}
	}
}

func TestRefusals(t *testing.T) {
	s := testServer(t)
	id, err := s.Add(Credential{Username: "reader", Password: "the-token", Servers: []string{"https://git.example.test"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, id, prompt, wantInError string
	}{
		{"another server", id, "Password for 'https://reader@lfs.example.test': ", "not for https://lfs.example.test"},
		{"another port", id, "Password for 'https://reader@git.example.test:8443': ", "not for"},
		{"another scheme", id, "Password for 'http://reader@git.example.test': ", "not for"},
		{"a server whose name only starts the same", id, "Password for 'https://reader@git.example.test.attacker.example': ", "not for"},
		{"an unknown id", "0123456789abcdef0123456789abcdef", "Password for 'https://reader@git.example.test': ", "no credential"},
		{"another question", id, "Passphrase for key '/root/.ssh/id_ed25519': ", "not one for a user name or a password"},
		{"no server in the question", id, "Password for 'somewhere': ", "names no server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ask(t, s, tc.id, tc.prompt)
			if err == nil || !strings.Contains(err.Error(), tc.wantInError) {
				t.Fatalf("got %q, %v; want an error with %q", got, err, tc.wantInError)
			}
			if got != "" || strings.Contains(err.Error(), "the-token") {
				t.Fatalf("something of the credential came back: %q, %v", got, err)
			}
		})
	}
	t.Run("after Remove", func(t *testing.T) {
		s.Remove(id)
		if _, err := ask(t, s, id, "Password for 'https://reader@git.example.test': "); err == nil {
			t.Fatal("a removed credential was given out")
		}
	})
}

func TestAddRefusesWhatIsNotAServer(t *testing.T) {
	s := testServer(t)
	for _, server := range []string{"", "git.example.test", "ssh://git.example.test", "https://"} {
		if _, err := s.Add(Credential{Username: "u", Password: "p", Servers: []string{server}}); err == nil {
			t.Errorf("%q was accepted as a server", server)
		}
	}
}

func TestAskWithoutAServer(t *testing.T) {
	t.Setenv(EnvSocket, "")
	t.Setenv(EnvID, "")
	if err := Ask("Password for 'https://git.example.test': ", &bytes.Buffer{}); err == nil {
		t.Fatal("no error without a server in the environment")
	}
}
