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

func add(t *testing.T, s *Server, credentials ...Credential) string {
	t.Helper()
	id, err := s.Add(credentials)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// The questions are the ones git 2.53 and git-lfs 3.7 were seen to ask, with and without
// credential.useHttpPath.
func TestAnswers(t *testing.T) {
	s := testServer(t)
	id := add(t, s,
		Credential{URL: "https://git.example.test", Username: "reader", Password: "the-token"},
		Credential{URL: "http://127.0.0.1:3900", Username: "local", Password: "local-token"},
	)
	for _, tc := range []struct {
		prompt, want string
	}{
		{"Username for 'https://git.example.test': ", "reader\n"},
		{"Password for 'https://reader@git.example.test': ", "the-token\n"},
		{`Username for "https://git.example.test"`, "reader\n"},
		{`Password for "https://reader@git.example.test"`, "the-token\n"},
		{"Username for 'https://git.example.test/team/repo.git': ", "reader\n"},
		{"Password for 'https://reader@git.example.test/team/repo.git': ", "the-token\n"},
		{`Password for "https://reader@git.example.test/team/repo.git/info/lfs"`, "the-token\n"},
		{"Password for 'http://local@127.0.0.1:3900': ", "local-token\n"},
		{"Password for 'https://reader@GIT.example.test': ", "the-token\n"},
		{"Password for 'https://reader@git.example.test:443': ", "the-token\n"},
		{"Password for 'https://git.example.test': ", "the-token\n"},
	} {
		got, err := ask(t, s, id, tc.prompt)
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q, %v", tc.prompt, got, err)
		}
	}
}

// Which credential a URL gets follows what git 2.53 was seen to do with credential.<url>
// settings, except that of two credentials for a URL the one with the longer path is taken
// whatever their order.
func TestTheCredentialWithTheLongestPathIsTaken(t *testing.T) {
	s := testServer(t)
	server := Credential{URL: "https://git.example.test", Username: "server", Password: "server-token"}
	team := Credential{URL: "https://git.example.test/team/", Username: "team", Password: "team-token"}
	repo := Credential{URL: "https://git.example.test/team/repo.git", Username: "repo", Password: "repo-token"}
	other := Credential{URL: "https://lfs.example.test:8443/store", Username: "lfs", Password: "lfs-token"}
	for _, order := range [][]Credential{{server, team, repo, other}, {other, repo, team, server}} {
		id := add(t, s, order...)
		for _, tc := range []struct {
			url, want string
		}{
			{"https://git.example.test/team/repo.git", "repo"},
			{"https://git.example.test/team/repo.git/info/lfs", "repo"},
			{"https://git.example.test/team/second.git", "team"},
			{"https://git.example.test/team", "team"},
			{"https://git.example.test/teams/repo.git", "server"},
			{"https://git.example.test/team/repo", "team"},
			{"https://git.example.test/Team/repo.git", "server"},
			{"https://git.example.test/else/repo.git", "server"},
			{"https://git.example.test", "server"},
			{"https://lfs.example.test:8443/store/objects", "lfs"},
		} {
			name, err := ask(t, s, id, "Username for '"+tc.url+"': ")
			if err != nil || name != tc.want+"\n" {
				t.Errorf("user name for %s: got %q, %v; want %q", tc.url, name, err, tc.want)
				continue
			}
			u := strings.Replace(tc.url, "://", "://"+tc.want+"@", 1)
			if got, err := ask(t, s, id, "Password for '"+u+"': "); err != nil || got != tc.want+"-token\n" {
				t.Errorf("password for %s: got %q, %v", u, got, err)
			}
		}
		for _, url := range []string{"https://lfs.example.test:8443", "https://lfs.example.test:8443/storehouse", "https://lfs.example.test/store"} {
			if got, err := ask(t, s, id, "Username for '"+url+"': "); err == nil {
				t.Errorf("%s got the user name %q", url, got)
			}
		}
		s.Remove(id)
	}
}

// A user name is taken from the question as git writes it, which is with few characters
// escaped, and as git-lfs writes it, which is escaped.
func TestUserNamesWithOtherCharacters(t *testing.T) {
	s := testServer(t)
	for _, tc := range []struct {
		username, git, lfs string
	}{
		{"someone@example.test", "someone@example.test", "someone%40example.test"},
		{"first last", "first last", "first%20last"},
		{"it's", "it's", "it%27s"},
		{"a/b", "a%2Fb", "a%2Fb"},
		{"100%", "100%25", "100%25"},
	} {
		id := add(t, s, Credential{URL: "https://git.example.test", Username: tc.username, Password: "the-token"})
		for _, prompt := range []string{
			"Password for 'https://" + tc.git + "@git.example.test/team/repo.git': ",
			`Password for "https://` + tc.lfs + `@git.example.test/team/repo.git"`,
		} {
			if got, err := ask(t, s, id, prompt); err != nil || got != "the-token\n" {
				t.Errorf("%q: got %q, %v", prompt, got, err)
			}
		}
		s.Remove(id)
	}
}

func TestRefusals(t *testing.T) {
	s := testServer(t)
	id := add(t, s,
		Credential{URL: "https://git.example.test", Username: "reader", Password: "the-token"},
		Credential{URL: "https://git.example.test/team/repo.git", Username: "deploy", Password: "deploy-token"},
	)
	for _, tc := range []struct {
		name, id, prompt, wantInError string
	}{
		{"another server", id, "Password for 'https://reader@lfs.example.test': ", "no credential for https://lfs.example.test"},
		{"another port", id, "Password for 'https://reader@git.example.test:8443': ", "no credential for"},
		{"another scheme", id, "Password for 'http://reader@git.example.test': ", "no credential for"},
		{"a server whose name only starts the same", id, "Password for 'https://reader@git.example.test.attacker.example': ", "no credential for"},
		{"a server named in the place of the user", id, "Password for 'https://git.example.test@attacker.example': ", "no credential for https://attacker.example"},
		{"a user name no credential has", id, "Password for 'https://someone@git.example.test': ", "no credential for"},
		{"the password of the repository for the user of the server", id, "Password for 'https://deploy@git.example.test/team/other.git': ", "no credential for"},
		{"an unknown id", "0123456789abcdef0123456789abcdef", "Password for 'https://reader@git.example.test': ", "no credentials under this id"},
		{"another question", id, "Passphrase for key '/root/.ssh/id_ed25519': ", "not one for a user name or a password"},
		{"a question without quotes", id, "Password for https://reader@git.example.test: ", "not one for a user name or a password"},
		{"no server in the question", id, "Password for 'somewhere': ", "names no server"},
		{"another transport", id, "Password for 'ssh://reader@git.example.test': ", "names no server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ask(t, s, tc.id, tc.prompt)
			if err == nil || !strings.Contains(err.Error(), tc.wantInError) {
				t.Fatalf("got %q, %v; want an error with %q", got, err, tc.wantInError)
			}
			if got != "" || strings.Contains(err.Error(), "token") {
				t.Fatalf("something of a credential came back: %q, %v", got, err)
			}
		})
	}
	t.Run("the user of the repository on the repository", func(t *testing.T) {
		if got, err := ask(t, s, id, "Password for 'https://reader@git.example.test/team/repo.git': "); err != nil || got != "the-token\n" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("after Remove", func(t *testing.T) {
		s.Remove(id)
		if _, err := ask(t, s, id, "Password for 'https://reader@git.example.test': "); err == nil {
			t.Fatal("a removed credential was given out")
		}
	})
}

func TestAddRefusesWhatACredentialCannotBeFor(t *testing.T) {
	s := testServer(t)
	for _, url := range []string{
		"", "git.example.test", "ssh://git.example.test", "https://", "https://:443/team",
		"https://reader@git.example.test", "https://reader:secret@git.example.test/team",
		"https://git.example.test/team?x=1", "https://git.example.test/team#part",
	} {
		_, err := s.Add([]Credential{{URL: url, Username: "u", Password: "p"}})
		if err == nil {
			t.Errorf("%q was accepted", url)
		} else if strings.Contains(err.Error(), "secret") && !strings.Contains(url, "secret") {
			t.Errorf("%q: %v", url, err)
		}
	}
	// The same place in two spellings.
	for _, pair := range [][2]string{
		{"https://git.example.test", "https://GIT.example.test:443/"},
		{"https://git.example.test/team", "https://git.example.test/team/"},
		{"http://git.example.test:80/a%20b", "http://git.example.test/a b"},
	} {
		if _, err := s.Add([]Credential{{URL: pair[0], Username: "a", Password: "p"}, {URL: pair[1], Username: "b", Password: "q"}}); err == nil || !strings.Contains(err.Error(), "two credentials for") {
			t.Errorf("%q and %q: %v", pair[0], pair[1], err)
		}
		a, errA := Normalize(pair[0])
		b, errB := Normalize(pair[1])
		if errA != nil || errB != nil || a != b {
			t.Errorf("Normalize: %q, %v and %q, %v", a, errA, b, errB)
		}
	}
	if got, err := Normalize("HTTPS://Git.Example.Test:443/Team/Repo.git/"); err != nil || got != "https://git.example.test/Team/Repo.git" {
		t.Errorf("Normalize: %q, %v", got, err)
	}
	if id, err := s.Add(nil); err != nil || id == "" {
		t.Errorf("no credentials: %q, %v", id, err)
	}
}

func TestAskWithoutAServer(t *testing.T) {
	t.Setenv(EnvSocket, "")
	t.Setenv(EnvID, "")
	if err := Ask("Password for 'https://git.example.test': ", &bytes.Buffer{}); err == nil {
		t.Fatal("no error without a server in the environment")
	}
}
