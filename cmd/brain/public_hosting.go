package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
)

// Leave room for the longest project label plus its separating dot.
const maxPublicBaseDomainBytes = 253 - 64

func publicProjectHost(domain, project string) (string, error) {
	canonical, err := canonicalPublicBaseDomain(domain)
	if err != nil || canonical == "" || !isValidProjectName(project) || project == "brain" || project == "traefik" {
		return "", errors.New("invalid or reserved public project hostname")
	}
	return project + "." + canonical, nil
}

type publicAppDomainKey struct{}

func withPublicAppDomain(cfg config, next http.Handler) http.Handler {
	domain := ""
	if cfg.PublicAppsEnabled {
		domain = cfg.PublicBaseDomain
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), publicAppDomainKey{}, domain)))
	})
}

func publicProjectURL(r *http.Request, project string) string {
	domain, _ := r.Context().Value(publicAppDomainKey{}).(string)
	host, err := publicProjectHost(domain, project)
	if err != nil {
		return ""
	}
	return "https://" + host
}

func validRoutedProject(r *http.Request, project string) bool {
	if !isValidProjectName(project) {
		return false
	}
	domain, _ := r.Context().Value(publicAppDomainKey{}).(string)
	if domain == "" {
		return true
	}
	_, err := publicProjectHost(domain, project)
	return err == nil
}

func canonicalPublicBaseDomain(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	domain := strings.ToLower(strings.TrimSuffix(value, "."))
	invalid := errors.New("OVEK_PUBLIC_BASE_DOMAIN must be a public DNS hostname without scheme, port, wildcard or whitespace")
	if len(domain) > maxPublicBaseDomainBytes || net.ParseIP(domain) != nil {
		return "", invalid
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return "", invalid
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", invalid
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' {
				return "", invalid
			}
		}
	}
	tld := labels[len(labels)-1]
	for _, reserved := range []string{"localhost", "local", "internal", "invalid", "test", "example"} {
		if tld == reserved {
			return "", invalid
		}
	}
	hasLetter := false
	for _, char := range tld {
		if char >= 'a' && char <= 'z' {
			hasLetter = true
		}
	}
	if !hasLetter {
		return "", invalid
	}
	return domain, nil
}

func renderPublicAppRoute(name, host, target, resolver string) string {
	rule := fmt.Sprintf("Host(`%s`)", host)
	return fmt.Sprintf(`http:
  routers:
    %s:
      entryPoints: [websecure]
      rule: %q
      service: %s
      tls:
        certResolver: %s
    %s-redirect:
      entryPoints: [web]
      rule: %q
      service: %s
      middlewares: [%s-https]
  middlewares:
    %s-https:
      redirectScheme:
        scheme: https
        permanent: true
  services:
    %s:
      loadBalancer:
        servers:
          - url: %q
`, name, rule, name, resolver, name, rule, name, name, name, name, target)
}
