package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func tagPageQuery(raw string) (url.Values, error) {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return nil, err
	}
	for key, values := range query {
		if len(values) != 1 {
			return nil, errors.New("duplicate tag pagination parameter")
		}
		switch key {
		case "n":
			if _, err := strconv.ParseUint(values[0], 10, 31); err != nil {
				return nil, err
			}
		case "last":
			if values[0] != "" && !tagPattern.MatchString(values[0]) {
				return nil, errors.New("invalid tag pagination cursor")
			}
		default:
			return nil, errors.New("unsupported tag pagination parameter")
		}
	}
	return query, nil
}

type tagsPage struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

func (c *mirrorCache) serveTags(w http.ResponseWriter, r *http.Request, repo resolvedRepository) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	page, next, err := c.fetchTags(ctx, repo, r.URL.RawQuery)
	if err != nil {
		readFetchFailed(w, r, repo, "tags", "", err, nil)
		return
	}
	if next != "" {
		w.Header().Set("Link", "</v2/"+repo.downstream+"/tags/list?"+next+`>; rel="next"`)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}

func (c *mirrorCache) fetchTags(ctx context.Context, repo resolvedRepository, query string) (tagsPage, string, error) {
	var page tagsPage
	usage, err := c.quota.acquire(repo.logicalRegistry)
	if err != nil {
		return page, "", diagnoseAt("quota_acquire", err)
	}
	defer c.quota.release(repo.logicalRegistry, usage)
	client, release, err := c.upstream.acquire(ctx, repo.source)
	if err != nil {
		return page, "", diagnoseAt("upstream_acquire", err)
	}
	defer release()

	u := upstreamResourceURL(repo.source, "tags", "list")
	u.RawQuery = query // Already checked by the fallback classifier.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return page, "", diagnoseFailure("upstream_request", "request_construction_failed", err)
	}
	resp, err := doUpstream(client, req, false)
	if err != nil {
		return page, "", err
	}
	defer resp.Body.Close()

	const maxPageBytes = 4 << 20
	const stage = "tags_response"
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil {
		return page, "", diagnoseAt(stage, err)
	}
	if len(body) > maxPageBytes {
		return page, "", diagnoseFailure(stage, "page_too_large", errors.New("upstream tag page exceeds size limit"))
	}
	if err := json.Unmarshal(body, &page); err != nil || page.Name != repo.source.RepositoryStr() {
		return page, "", diagnoseFailure(stage, "invalid_tags_page", errors.New("invalid upstream tag page"))
	}
	next, err := nextTagPage(u, resp.Header.Values("Link"))
	if err != nil {
		return page, "", diagnoseFailure(stage, "invalid_pagination_link", err)
	}
	page.Name = repo.downstream
	return page, next, nil
}

var errTagPageLink = errors.New("invalid upstream tag pagination link")

// Only the cursor crosses the upstream/downstream boundary. Each client page
// repeats the backend authorization and lookup; Mirror never follows Link.
func nextTagPage(current url.URL, links []string) (string, error) {
	if len(links) == 0 {
		return "", nil
	}
	if len(links) != 1 {
		return "", errTagPageLink
	}
	target, params, ok := strings.Cut(strings.TrimSpace(links[0]), ">")
	if !ok || !strings.HasPrefix(target, "<") {
		return "", errTagPageLink
	}
	if _, attrs, err := mime.ParseMediaType("link" + params); err != nil || attrs["rel"] != "next" {
		return "", errTagPageLink
	}
	next, err := current.Parse(target[1:])
	if err != nil || next.Scheme != current.Scheme || !strings.EqualFold(next.Hostname(), current.Hostname()) ||
		(next.Port() != "" && next.Port() != "443") || next.User != nil || next.Fragment != "" || next.EscapedPath() != current.EscapedPath() {
		return "", errTagPageLink
	}
	query, err := tagPageQuery(next.RawQuery)
	if err != nil || query.Get("last") == "" || query.Get("last") == current.Query().Get("last") {
		return "", errTagPageLink
	}
	return query.Encode(), nil
}
