// Package askpass hands credentials to git and git-lfs without putting them into arguments,
// the environment or a file.
//
// Git asks the program named by GIT_ASKPASS for a user name and a password. Here that program
// is the driver's own binary: it passes the question on to the driver over a Unix socket,
// together with an id from its environment, and prints the answer. The question names the URL
// git is talking to. A credential is given out only for the URL it was added for and the URLs
// below it, which is how git itself matches a credential to a URL.
package askpass

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The names of the environment variables through which the askpass program finds the server
// and names its credentials.
const (
	EnvSocket = "GITLFS_CSI_ASKPASS_SOCKET"
	EnvID     = "GITLFS_CSI_ASKPASS_ID"
)

// Credential is a user name and a password or token, and the URL they are for.
type Credential struct {
	// URL is where the credential may be sent: a server, such as "https://git.example.com", or
	// a path on one, such as "https://git.example.com/team/repo.git". The credential is for
	// that URL and everything below it.
	URL      string
	Username string
	Password string
}

// location is a URL as git compares it when it looks for a credential.
type location struct {
	scheme string
	// host is in lower case, with the port unless it is the scheme's own.
	host string
	// path holds the parts between the slashes.
	path []string
}

func (l location) String() string {
	s := l.scheme + "://" + l.host
	for _, part := range l.path {
		s += "/" + url.PathEscape(part)
	}
	return s
}

// covers reports whether a credential for l is one for other: the same scheme and host, and
// the same path or one below it.
func (l location) covers(other location) bool {
	return l.scheme == other.scheme && l.host == other.host &&
		len(l.path) <= len(other.path) && slices.Equal(l.path, other.path[:len(l.path)])
}

// cutUser takes the user name out of a URL, as it is written there. Git puts a user name into
// its question with few characters escaped, so the URL may only parse without it.
func cutUser(raw string) (rest, user string, found bool) {
	i := strings.Index(raw, "://")
	if i < 0 {
		return raw, "", false
	}
	start := i + len("://")
	end := len(raw)
	if j := strings.IndexByte(raw[start:], '/'); j >= 0 {
		end = start + j
	}
	at := strings.LastIndexByte(raw[start:end], '@')
	if at < 0 {
		return raw, "", false
	}
	return raw[:start] + raw[start+at+1:], raw[start : start+at], true
}

// parse reads an http or https URL. The user name is returned apart; it is not part of the
// location.
func parse(raw string) (location, string, error) {
	rest, user, _ := cutUser(raw)
	username, err := url.PathUnescape(user)
	if err != nil {
		return location{}, "", errors.New("not a URL")
	}
	u, err := url.Parse(rest)
	if err != nil {
		return location{}, "", errors.New("not a URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return location{}, "", errors.New("not an http or https URL with a host")
	}
	l := location{scheme: u.Scheme, host: strings.ToLower(u.Host)}
	port := ":443"
	if u.Scheme == "http" {
		port = ":80"
	}
	l.host = strings.TrimSuffix(strings.TrimSuffix(l.host, port), ":")
	for part := range strings.SplitSeq(u.EscapedPath(), "/") {
		if part == "" {
			continue
		}
		if part, err = url.PathUnescape(part); err != nil {
			return location{}, "", errors.New("not a URL")
		}
		l.path = append(l.path, part)
	}
	return l, username, nil
}

// Normalize returns the URL of a credential in the one spelling that compares equal for all
// URLs git treats as the same place. A URL a credential cannot be for is an error: one that is
// not http or https, or that carries a user name, a query or a fragment.
func Normalize(raw string) (string, error) {
	l, err := credentialLocation(raw)
	if err != nil {
		return "", err
	}
	return l.String(), nil
}

func credentialLocation(raw string) (location, error) {
	l, _, err := parse(raw)
	if err != nil {
		return location{}, err
	}
	_, _, user := cutUser(raw)
	// parse succeeded, so this does too.
	if u, _ := url.Parse(raw); user || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return location{}, errors.New("a user name, a query or a fragment is not part of the URL a credential is for")
	}
	return l, nil
}

type entry struct {
	at                 location
	username, password string
}

// Server answers the askpass program. It is safe for concurrent use.
type Server struct {
	listener net.Listener
	path     string
	done     chan struct{}

	mu sync.Mutex
	// sets holds the credentials of each git command that is running, by its id.
	sets map[string][]entry
}

// Listen starts a server on a new Unix socket at path.
func Listen(path string) (*Server, error) {
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("askpass: %w", err)
	}
	s := &Server{listener: l, path: path, done: make(chan struct{}), sets: map[string][]entry{}}
	go s.serve()
	return s, nil
}

// Close stops the server and removes its socket.
func (s *Server) Close() error {
	err := s.listener.Close()
	<-s.done
	return err
}

// Add makes credentials available to one git command and returns the id its askpass program
// has to present. Two credentials for the same URL are an error: there would be no telling
// which one a server gets. Remove the id when the command has ended.
func (s *Server) Add(credentials []Credential) (string, error) {
	set := make([]entry, 0, len(credentials))
	for _, c := range credentials {
		at, err := credentialLocation(c.URL)
		if err != nil {
			return "", fmt.Errorf("askpass: credential URL %q: %w", c.URL, err)
		}
		for _, other := range set {
			if slices.Equal(at.path, other.at.path) && at.covers(other.at) {
				return "", fmt.Errorf("askpass: two credentials for %s", at)
			}
		}
		set = append(set, entry{at: at, username: c.Username, password: c.Password})
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("askpass: %w", err)
	}
	id := hex.EncodeToString(raw)
	s.mu.Lock()
	s.sets[id] = set
	s.mu.Unlock()
	return id, nil
}

// Remove forgets the credentials under the given id.
func (s *Server) Remove(id string) {
	s.mu.Lock()
	delete(s.sets, id)
	s.mu.Unlock()
}

// Environ returns the environment entries that make git and git-lfs ask this server through
// program, the path of a binary that calls Ask.
func (s *Server) Environ(id, program string) []string {
	return []string{"GIT_ASKPASS=" + program, EnvSocket + "=" + s.path, EnvID + "=" + id}
}

type request struct {
	ID     string `json:"id"`
	Prompt string `json:"prompt"`
}

type response struct {
	Value string `json:"value,omitempty"`
	Error string `json:"error,omitempty"`
}

const (
	exchangeTimeout = 10 * time.Second
	maxRequestBytes = 64 << 10
)

func (s *Server) serve() {
	defer close(s.done)
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *Server) handle(conn net.Conn) {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(exchangeTimeout)); err != nil {
		return
	}
	var req request
	if err := json.NewDecoder(io.LimitReader(conn, maxRequestBytes)).Decode(&req); err != nil {
		return
	}
	var resp response
	value, err := s.answer(req)
	if err != nil {
		resp.Error = err.Error()
	} else {
		resp.Value = value
	}
	// The askpass program reports a failed exchange itself.
	_ = json.NewEncoder(conn).Encode(resp)
}

// question takes apart what git ("Password for 'https://user@host/path': ") and git-lfs
// ("Password for \"https://user@host/path\"") ask.
func question(prompt string) (password bool, rawURL string, ok bool) {
	rest, found := strings.CutPrefix(prompt, "Username for ")
	if !found {
		if rest, found = strings.CutPrefix(prompt, "Password for "); !found {
			return false, "", false
		}
		password = true
	}
	rest = strings.TrimRight(rest, " ")
	// git-lfs writes the URL as a quoted string.
	if u, err := strconv.Unquote(rest); err == nil && strings.HasPrefix(rest, `"`) {
		return password, u, true
	}
	rest = strings.TrimSuffix(rest, ":")
	if len(rest) > 2 && rest[0] == '\'' && rest[len(rest)-1] == '\'' {
		return password, rest[1 : len(rest)-1], true
	}
	return false, "", false
}

func (s *Server) answer(req request) (string, error) {
	s.mu.Lock()
	set, ok := s.sets[req.ID]
	s.mu.Unlock()
	if !ok {
		return "", errors.New("no credentials under this id")
	}
	password, raw, ok := question(req.Prompt)
	if !ok {
		return "", errors.New("the question is not one for a user name or a password")
	}
	asked, username, err := parse(raw)
	if err != nil {
		return "", fmt.Errorf("the question names no server: %w", err)
	}
	// Of the credentials for this URL, the one whose own URL is the longest.
	var best *entry
	for i := range set {
		e := &set[i]
		if !e.at.covers(asked) {
			continue
		}
		// A password goes only with the user name it belongs to.
		if password && username != "" && username != e.username {
			continue
		}
		if best == nil || len(e.at.path) > len(best.at.path) {
			best = e
		}
	}
	switch {
	case best == nil:
		return "", fmt.Errorf("no credential for %s", asked)
	case password:
		return best.password, nil
	}
	return best.username, nil
}

// Program runs the askpass program if the process was started as one: by git, with the question
// as its only argument and the server's socket in the environment. It reports whether it was,
// and then the status to exit with. Any binary that is to be named as the askpass program calls
// it before anything else.
func Program(args []string, stdout, stderr io.Writer) (ran bool, status int) {
	if os.Getenv(EnvSocket) == "" || len(args) != 2 {
		return false, 0
	}
	if err := Ask(args[1], stdout); err != nil {
		fmt.Fprintln(stderr, err)
		return true, 1
	}
	return true, 0
}

// Ask is the askpass program: it sends the question git passed as its argument to the server
// named in the environment and writes the answer, followed by a newline, to out.
func Ask(prompt string, out io.Writer) error {
	path, id := os.Getenv(EnvSocket), os.Getenv(EnvID)
	if path == "" || id == "" {
		return fmt.Errorf("askpass: %s and %s are not set", EnvSocket, EnvID)
	}
	conn, err := net.DialTimeout("unix", path, exchangeTimeout)
	if err != nil {
		return fmt.Errorf("askpass: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(exchangeTimeout)); err != nil {
		return fmt.Errorf("askpass: %w", err)
	}
	if err := json.NewEncoder(conn).Encode(request{ID: id, Prompt: prompt}); err != nil {
		return fmt.Errorf("askpass: %w", err)
	}
	var resp response
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&resp); err != nil {
		return fmt.Errorf("askpass: %w", err)
	}
	if resp.Error != "" {
		return fmt.Errorf("askpass: %s", resp.Error)
	}
	_, err = fmt.Fprintln(out, resp.Value)
	return err
}
