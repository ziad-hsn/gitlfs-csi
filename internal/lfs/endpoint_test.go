package lfs

import (
	"strings"
	"testing"
)

func TestResolveEndpoint(t *testing.T) {
	const gitURL = "https://git.example.test/team/models.git"
	tests := []struct {
		name       string
		configured string
		configFile string // "-" means the repository has no config file
		gitURL     string
		want       string
		wantErr    string
	}{
		{
			name: "configured wins", configured: "https://lfs.example.test/a/info/lfs/",
			configFile: "[lfs]\n\turl = https://other.example.test/b\n", gitURL: gitURL,
			want: "https://lfs.example.test/a/info/lfs",
		},
		{name: "configured invalid", configured: "ssh://lfs.example.test/a", configFile: "-", gitURL: gitURL, wantErr: "configured LFS URL: scheme"},
		{
			name: "config file", configFile: "[lfs]\n\turl = https://lfs.example.test/repository/models\n", gitURL: gitURL,
			want: "https://lfs.example.test/repository/models",
		},
		{
			name: "config file, other case and quotes", configFile: "[LFS]\n  URL = \"https://lfs.example.test/q\" ; comment\n", gitURL: gitURL,
			want: "https://lfs.example.test/q",
		},
		{
			name: "config file, last value wins", configFile: "[lfs]\nurl = https://first.example.test/x\nurl = https://last.example.test/y\n", gitURL: gitURL,
			want: "https://last.example.test/y",
		},
		{
			name: "config file with both settings", configFile: "[remote \"origin\"]\nlfsurl = https://r.example.test/x\n[lfs]\nurl = https://lfs.example.test/y\n", gitURL: gitURL,
			want: "https://lfs.example.test/y",
		},
		{name: "config file without lfs.url", configFile: "[lfs]\n\tfetchexclude = *.bin\n", gitURL: gitURL, want: gitURL + "/info/lfs"},
		{name: "empty config file", configFile: "", gitURL: gitURL, want: gitURL + "/info/lfs"},
		{name: "no config file", configFile: "-", gitURL: gitURL, want: gitURL + "/info/lfs"},
		{name: "git URL without .git", configFile: "-", gitURL: "https://git.example.test/team/models", want: gitURL + "/info/lfs"},
		{name: "git URL with trailing slash", configFile: "-", gitURL: gitURL + "/", want: gitURL + "/info/lfs"},
		{name: "git URL invalid", configFile: "-", gitURL: "git@git.example.test:team/models.git", wantErr: "git URL: "},
		{name: "config file URL with userinfo", configFile: "[lfs]\nurl = https://user:hunter2@lfs.example.test/x\n", gitURL: gitURL, wantErr: ".lfsconfig: lfs.url: must not contain userinfo"},
		{name: "config file URL over ssh", configFile: "[lfs]\nurl = ssh://git@lfs.example.test/x\n", gitURL: gitURL, wantErr: ".lfsconfig: lfs.url: scheme"},
		{name: "config file URL with query", configFile: "[lfs]\nurl = https://lfs.example.test/x?token=hunter2\n", gitURL: gitURL, wantErr: ".lfsconfig: lfs.url: must not contain a query"},
		{name: "config file does not parse", configFile: "[lfs\nurl = x\n", gitURL: gitURL, wantErr: ".lfsconfig: "},
		{name: "config file with only a remote URL", configFile: "[remote \"origin\"]\n\tlfsurl = https://r.example.test/x\n", gitURL: gitURL, wantErr: "remote.origin.lfsurl is set but lfs.url is not"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var configFile []byte
			if tt.configFile != "-" {
				configFile = []byte(tt.configFile)
			}
			got, err := ResolveEndpoint(tt.configured, configFile, tt.gitURL)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %q, %v; want an error containing %q", got, err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "hunter2") {
					t.Fatalf("error contains the secret: %v", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
