package repository

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// urlPattern mirrors the CRD CEL rule: http(s) scheme, a host, no userinfo, no whitespace.
var urlPattern = regexp.MustCompile(`^https?://[^/?#@\s]+([/?#].*)?$`)

const (
	maxURLLength  = 2048
	maxNamespaces = 256
)

// validate checks the spec against the same rules the CRD enforces on the API server. The driver
// calls it on every object it reads, so an object stored without those rules is still rejected.
func (s *Spec) validate() error {
	var errs []error
	if err := validateURL("spec.git.url", s.Git.URL); err != nil {
		errs = append(errs, err)
	}
	if err := validateSecretRef("spec.git.credentialsSecretRef", s.Git.CredentialsSecretRef); err != nil {
		errs = append(errs, err)
	}
	if s.LFS != nil {
		if s.LFS.URL != "" {
			if err := validateURL("spec.lfs.url", s.LFS.URL); err != nil {
				errs = append(errs, err)
			}
		}
		if err := validateSecretRef("spec.lfs.credentialsSecretRef", s.LFS.CredentialsSecretRef); err != nil {
			errs = append(errs, err)
		}
	}
	if len(s.AllowedNamespaces) == 0 {
		errs = append(errs, errors.New("spec.allowedNamespaces must not be empty"))
	}
	if len(s.AllowedNamespaces) > maxNamespaces {
		errs = append(errs, fmt.Errorf("spec.allowedNamespaces has %d entries, at most %d", len(s.AllowedNamespaces), maxNamespaces))
	}
	seen := make(map[string]struct{}, len(s.AllowedNamespaces))
	for i, ns := range s.AllowedNamespaces {
		if len(validation.IsDNS1123Label(ns)) > 0 {
			errs = append(errs, fmt.Errorf("spec.allowedNamespaces[%d] %q is not a valid namespace name", i, ns))
			continue
		}
		if _, dup := seen[ns]; dup {
			errs = append(errs, fmt.Errorf("spec.allowedNamespaces[%d] %q is duplicated", i, ns))
		}
		seen[ns] = struct{}{}
	}
	return errors.Join(errs...)
}

// AllowsNamespace reports whether pods in namespace may mount the repository.
func (s *Spec) AllowsNamespace(namespace string) bool {
	for _, ns := range s.AllowedNamespaces {
		if ns == namespace {
			return true
		}
	}
	return false
}

func validateURL(field, raw string) error {
	if raw == "" {
		return fmt.Errorf("%s is required", field)
	}
	if len(raw) > maxURLLength {
		return fmt.Errorf("%s is longer than %d bytes", field, maxURLLength)
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return fmt.Errorf("%s: scheme must be http or https", field)
	}
	if !urlPattern.MatchString(raw) {
		return fmt.Errorf("%s: must have a host and must not contain userinfo or whitespace", field)
	}
	// The clients append paths to the URL, so it cannot carry a query or fragment.
	if strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("%s: must not contain a query or fragment", field)
	}
	// The pattern is a prefilter; the URL parser is the authority on what the client will dial.
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", field, redactURLError(err))
	}
	if u.User != nil {
		return fmt.Errorf("%s: must not contain userinfo", field)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%s: missing host", field)
	}
	return nil
}

// redactURLError drops the URL that url.Error embeds, in case a value carried a credential.
func redactURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func validateSecretRef(field string, ref *SecretRef) error {
	if ref == nil {
		return nil
	}
	if len(validation.IsDNS1123Subdomain(ref.Name)) > 0 {
		return fmt.Errorf("%s.name %q is not a valid secret name", field, ref.Name)
	}
	return nil
}
