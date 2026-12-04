package repository

import (
	"strings"
	"testing"
)

func validSpec() Spec {
	return Spec{
		Git:               Git{URL: "http://git.example.test/team/models.git", CredentialsSecretRef: &SecretRef{Name: "git-creds"}},
		LFS:               &LFS{URL: "https://lfs.example.test/repository/models/info/lfs", CredentialsSecretRef: &SecretRef{Name: "lfs-creds"}},
		AllowedNamespaces: []string{"ml"},
	}
}

func TestSpecValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Spec)
		wantErr string // substring; empty means valid
	}{
		{"valid", func(*Spec) {}, ""},
		{"no lfs section", func(s *Spec) { s.LFS = nil }, ""},
		{"lfs without url", func(s *Spec) { s.LFS = &LFS{} }, ""},
		{"anonymous git", func(s *Spec) { s.Git.CredentialsSecretRef = nil }, ""},
		{"git url missing", func(s *Spec) { s.Git.URL = "" }, "spec.git.url is required"},
		{"git ssh scheme", func(s *Spec) { s.Git.URL = "ssh://git@host/repo.git" }, "scheme must be http or https"},
		{"git scp-like", func(s *Spec) { s.Git.URL = "git@host:repo.git" }, "scheme must be http or https"},
		{"git file scheme", func(s *Spec) { s.Git.URL = "file:///srv/repo" }, "scheme must be http or https"},
		{"git userinfo", func(s *Spec) { s.Git.URL = "https://user:pw@host/repo.git" }, "userinfo"},
		{"git user only", func(s *Spec) { s.Git.URL = "https://user@host/repo.git" }, "userinfo"},
		{"git no host", func(s *Spec) { s.Git.URL = "https:///repo.git" }, "must have a host"},
		{"git whitespace", func(s *Spec) { s.Git.URL = "https://host/re po.git" }, ""}, // path whitespace is the URL parser's call, not a userinfo leak
		{"git host whitespace", func(s *Spec) { s.Git.URL = "https://ho st/repo.git" }, "whitespace"},
		{"git at sign in path is fine", func(s *Spec) { s.Git.URL = "https://host/a@b/repo.git" }, ""},
		{"git too long", func(s *Spec) { s.Git.URL = "https://host/" + strings.Repeat("a", 2048) }, "longer than"},
		{"git query", func(s *Spec) { s.Git.URL = "https://host/repo.git?x=1" }, "spec.git.url: must not contain a query or fragment"},
		{"git empty query", func(s *Spec) { s.Git.URL = "https://host/repo.git?" }, "query or fragment"},
		{"git fragment", func(s *Spec) { s.Git.URL = "https://host/repo.git#main" }, "query or fragment"},
		{"lfs query", func(s *Spec) { s.LFS.URL = "https://host/lfs?x=1" }, "spec.lfs.url: must not contain a query or fragment"},
		{"lfs bad scheme", func(s *Spec) { s.LFS.URL = "ftp://host/lfs" }, "spec.lfs.url"},
		{"lfs userinfo", func(s *Spec) { s.LFS.URL = "https://u:p@host/lfs" }, "spec.lfs.url"},
		{"secret name empty", func(s *Spec) { s.Git.CredentialsSecretRef = &SecretRef{} }, "not a valid secret name"},
		{"secret name uppercase", func(s *Spec) { s.LFS.CredentialsSecretRef = &SecretRef{Name: "Creds"} }, "not a valid secret name"},
		{"secret name empty label", func(s *Spec) { s.Git.CredentialsSecretRef = &SecretRef{Name: "a..b"} }, "not a valid secret name"},
		{"secret name too long", func(s *Spec) { s.Git.CredentialsSecretRef = &SecretRef{Name: strings.Repeat("a", 254)} }, "not a valid secret name"},
		{"namespace too long", func(s *Spec) { s.AllowedNamespaces = []string{strings.Repeat("a", 64)} }, "not a valid namespace name"},
		{"namespaces empty", func(s *Spec) { s.AllowedNamespaces = nil }, "must not be empty"},
		{"namespace invalid", func(s *Spec) { s.AllowedNamespaces = []string{"Bad_NS"} }, "not a valid namespace name"},
		{"namespace wildcard", func(s *Spec) { s.AllowedNamespaces = []string{"*"} }, "not a valid namespace name"},
		{"namespace duplicate", func(s *Spec) { s.AllowedNamespaces = []string{"a", "a"} }, "duplicated"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validSpec()
			tt.mutate(&s)
			err := s.validate()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestErrorsDoNotLeakCredentials(t *testing.T) {
	s := validSpec()
	s.Git.URL = "https://user:hunter2@host/repo.git"
	err := s.validate()
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("error leaks the password: %v", err)
	}
}

func TestAllowsNamespace(t *testing.T) {
	s := validSpec()
	if !s.AllowsNamespace("ml") {
		t.Error("ml must be allowed")
	}
	if s.AllowsNamespace("other") || s.AllowsNamespace("") {
		t.Error("other and empty namespaces must be refused")
	}
}
