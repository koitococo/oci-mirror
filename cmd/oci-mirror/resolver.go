package main

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"

	"github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/name"
)

const (
	dockerHub         = "docker.io"
	dockerHubLegacy   = "index.docker.io"
	dockerHubEndpoint = "registry-1.docker.io"
)

type resolvedRepository struct {
	downstream        string // Repository used for Zot authorization and Mirror cache scope.
	logicalRegistry   string
	source            name.Repository
	implicitDockerHub bool
}

func registryDNS(host string) bool {
	_, err := netip.ParseAddr(host)
	return err != nil && len(host) <= 253 && dnsPattern.MatchString(host)
}

func logicalRegistry(host string) string {
	switch host {
	case dockerHubLegacy, dockerHubEndpoint:
		return dockerHub
	default:
		return host
	}
}

func registryFlag(set map[string]struct{}) func(string) error {
	return func(host string) error {
		host = strings.ToLower(host)
		if !registryDNS(host) {
			return errors.New("registry policy requires a DNS hostname without port or IP literal")
		}
		set[logicalRegistry(host)] = struct{}{}
		return nil
	}
}

func repositoryPrefixFlag(set map[string]struct{}) func(string) error {
	return func(pattern string) error {
		prefix, ok := strings.CutSuffix(pattern, "/*")
		if !ok {
			return errors.New("expected a repository prefix ending in /*, e.g. private/*")
		}
		if _, err := resolveRepository(prefix); err != nil {
			return err
		}
		set[prefix] = struct{}{}
		return nil
	}
}

func resolveRepository(raw string) (resolvedRepository, error) {
	if raw != strings.ToLower(raw) || strings.ContainsAny(raw, ":@") {
		return resolvedRepository{}, errors.New("expected a lowercase OCI repository without port, tag or digest")
	}
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return resolvedRepository{}, err
	}
	host := reference.Domain(named)
	if !registryDNS(host) {
		return resolvedRepository{}, errors.New("upstream registry must be a DNS hostname without port or IP literal")
	}
	logical := logicalRegistry(host)
	if logical == dockerHub {
		if host == dockerHubEndpoint {
			// The Docker parser knows docker.io, not its wire endpoint alias.
			named, err = reference.ParseNormalizedNamed(dockerHub + "/" + reference.Path(named))
			if err != nil {
				return resolvedRepository{}, err
			}
		}
		host = dockerHubEndpoint
	}
	upstream, err := name.NewRepository(host+"/"+reference.Path(named), name.StrictValidation)
	if err != nil {
		return resolvedRepository{}, err
	}
	first, _, hasNamespace := strings.Cut(raw, "/")
	implicit := logical == dockerHub && (!hasNamespace || logicalRegistry(first) != dockerHub)
	return resolvedRepository{
		downstream: raw, logicalRegistry: logical, source: upstream, implicitDockerHub: implicit,
	}, nil
}

type fallbackPolicy struct {
	allowed, denied, localOnlyPrefixes map[string]struct{}
	self                               string // Public DNS hostname, not an upstream source.
}

func (p fallbackPolicy) localOnly(repository string) bool {
	if len(p.localOnlyPrefixes) != 0 {
		for parent := repository; ; {
			slash := strings.LastIndexByte(parent, '/')
			if slash < 0 {
				break
			}
			parent = parent[:slash]
			if _, local := p.localOnlyPrefixes[parent]; local {
				return true
			}
		}
	}
	return false
}

func (p fallbackPolicy) rejection(repo resolvedRepository) string {
	if p.localOnly(repo.downstream) {
		return "repository_local_only"
	}
	if p.self != "" && repo.logicalRegistry == logicalRegistry(p.self) {
		return "registry_denied"
	}
	if _, denied := p.denied[repo.logicalRegistry]; denied {
		return "registry_denied"
	}
	if _, allowed := p.allowed[repo.logicalRegistry]; len(p.allowed) != 0 && !allowed {
		return "registry_not_allowed"
	}
	return ""
}

// classify runs only after a candidate backend 404. Normalization chooses
// the upstream without changing the backend's repository name or authority.
func (p fallbackPolicy) classify(r *http.Request) (readRequest, string) {
	return p.classifyRead(r, "")
}

func registryReadPath(r *http.Request, namespaced bool) (string, string, string) {
	if r.URL.EscapedPath() != r.URL.Path {
		return "", "", ""
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/v2/")
	if !ok {
		return "", "", ""
	}
	refSep := strings.LastIndexByte(path, '/')
	if refSep < 0 {
		return "", "", ""
	}
	kindSep := strings.LastIndexByte(path[:refSep], '/')
	if kindSep < 0 {
		return "", "", ""
	}
	kind, ref := path[kindSep+1:refSep], path[refSep+1:]
	switch kind {
	case "manifests":
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			(!tagPattern.MatchString(ref) && !digestPattern.MatchString(ref)) {
			return "", "", ""
		}
	case "blobs":
		if (r.Method != http.MethodGet && !(namespaced && r.Method == http.MethodHead)) || !digestPattern.MatchString(ref) {
			return "", "", ""
		}
	case "tags":
		if namespaced || r.Method != http.MethodGet || ref != "list" {
			return "", "", ""
		}
		if r.URL.RawQuery != "" {
			if _, err := tagPageQuery(r.URL.RawQuery); err != nil {
				return "", "", ""
			}
		}
	default:
		return "", "", ""
	}
	if !namespaced && kind != "tags" && (r.URL.RawQuery != "" || r.URL.ForceQuery) {
		return "", "", ""
	}
	return path[:kindSep], kind, ref
}

func (p fallbackPolicy) classifyRead(r *http.Request, namespace string) (readRequest, string) {
	original, kind, ref := registryReadPath(r, namespace != "")
	if kind == "" {
		return readRequest{}, ""
	}
	repository := original
	if namespace != "" {
		if first, rest, ok := strings.Cut(original, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
			if logicalRegistry(first) != namespace {
				return readRequest{}, "namespace_mismatch"
			}
			repository = rest
		}
	}
	bare := repository
	if namespace != "" {
		repository = namespace + "/" + bare
	}
	repo, err := resolveRepository(repository)
	read := readRequest{kind: kind, reference: ref, repository: repo}
	if err != nil {
		return read, "invalid_repository"
	}
	if namespace != "" {
		normalized := repo.source.RepositoryStr()
		repo.downstream = namespace + "/" + normalized
		read.repository = repo
		if p.localOnly(original) || p.localOnly(bare) || p.localOnly(normalized) {
			return read, "repository_local_only"
		}
	}
	if kind == "tags" && repo.implicitDockerHub {
		return readRequest{}, ""
	}
	return read, p.rejection(repo)
}
