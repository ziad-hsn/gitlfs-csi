// Package askpass hands credentials to git and git-lfs without putting them into arguments,
// the environment or a file.
//
// Git asks the program named by GIT_ASKPASS for a user name and a password. Here that program
// is the driver's own binary: it passes the question on to the driver over a Unix socket,
// together with an id from its environment, and prints the answer. A credential is given out
// only for the servers it was added for; the question names the server.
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
	"regexp"
	"strings"
	"sync"
	"time"
)

// The names of the environment variables through which the askpass program finds the server
// and names its credential.
const (
	EnvSocket = "GITLFS_CSI_ASKPASS_SOCKET"
	EnvID     = "GITLFS_CSI_ASKPASS_ID"
)

// Credential is a user name and a password or token for the servers in Servers.
type Credential struct {
	Username string
	Password string
	// Servers are the servers the credential may be sent to, each as scheme and host, such as
	// "https://git.example.com". This is what git itself matches a credential by.
	Servers []string
}

// Server answers the askpass program. It is safe for concurrent use.
type Server struct {
	listener net.Listener
	path     string
	done     chan struct{}

	mu          sync.Mutex
	credentials map[string]Credential
}

// Listen starts a server on a new Unix socket at path.
func Listen(path string) (*Server, error) {
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("askpass: %w", err)
	}
	s := &Server{listener: l, path: path, done: make(chan struct{}), credentials: map[string]Credential{}}
	go s.serve()
	return s, nil
}

// Close stops the server and removes its socket.
func (s *Server) Close() error {
	err := s.listener.Close()
	<-s.done
	return err
}

// Add makes a credential available and returns the id the askpass program has to present.
// Remove it when the git command has ended.
func (s *Server) Add(c Credential) (string, error) {
	servers := make([]string, 0, len(c.Servers))
	for _, server := range c.Servers {
		key, err := serverKey(server)
		if err != nil {
			return "", fmt.Errorf("askpass: server %q: %w", server, err)
		}
		servers = append(servers, key)
	}
	c.Servers = servers
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("askpass: %w", err)
	}
	id := hex.EncodeToString(raw)
	s.mu.Lock()
	s.credentials[id] = c
	s.mu.Unlock()
	return id, nil
}

// Remove forgets the credential with the given id.
func (s *Server) Remove(id string) {
	s.mu.Lock()
	delete(s.credentials, id)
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

// promptPattern matches what git ("Password for 'https://user@host': ") and git-lfs
// ("Password for \"https://user@host\"") ask.
var promptPattern = regexp.MustCompile(`^(Username|Password) for ['"]([^'"]+)['"]:? ?$`)

func (s *Server) answer(req request) (string, error) {
	s.mu.Lock()
	c, ok := s.credentials[req.ID]
	s.mu.Unlock()
	if !ok {
		return "", errors.New("no credential under this id")
	}
	m := promptPattern.FindStringSubmatch(req.Prompt)
	if m == nil {
		return "", errors.New("the question is not one for a user name or a password")
	}
	key, err := serverKey(m[2])
	if err != nil {
		return "", fmt.Errorf("the question names no server: %w", err)
	}
	for _, server := range c.Servers {
		if server == key {
			if m[1] == "Username" {
				return c.Username, nil
			}
			return c.Password, nil
		}
	}
	return "", fmt.Errorf("the credential is not for %s", key)
}

// serverKey reduces a URL to scheme and host, with the port when one is given.
func serverKey(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("not a URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("not an http or https URL with a host")
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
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
