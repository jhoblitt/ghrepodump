package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	apiBase   = "https://api.github.com"
	apiVerHdr = "2022-11-28"
)

type Repo struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	HTMLURL       string `json:"html_url"`
	Private       bool   `json:"private"`
	Fork          bool   `json:"fork"`
	DefaultBranch string `json:"default_branch"`
	Owner         struct {
		Login string `json:"login"`
	} `json:"owner"`
}

type CommitListItem struct {
	SHA    string `json:"sha"`
	Commit struct {
		Author struct {
			Date time.Time `json:"date"`
		} `json:"author"`
		Committer struct {
			Date time.Time `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

func main() {
	token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	if token == "" {
		fmt.Fprintln(os.Stderr, "ERROR: GITHUB_TOKEN is not set")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 30 * time.Second}

	repos, err := listOwnedRepos(ctx, client, token)
	if err != nil {
		fatal(err)
	}

	// Filter: public + source (interpreted as not a fork)
	filtered := make([]Repo, 0, len(repos))
	for _, r := range repos {
		if r.Private {
			continue
		}
		if r.Fork {
			continue
		}
		filtered = append(filtered, r)
	}

	w := csv.NewWriter(os.Stdout)
	defer w.Flush()

	// Header row
	if err := w.Write([]string{"title", "first_commit_date", "description", "url"}); err != nil {
		fatal(err)
	}

	for _, r := range filtered {
		firstDate, err := firstCommitDate(ctx, client, token, r.Owner.Login, r.Name, r.DefaultBranch)
		if err != nil {
			// If a repo has no commits or some edge-case, keep going but note it.
			fmt.Fprintf(os.Stderr, "WARN: %s/%s: %v\n", r.Owner.Login, r.Name, err)
			continue
		}

		desc := r.Description
		if desc == "" {
			desc = ""
		}

		// Use YYYY-MM-DD for readability
		dateStr := firstDate.Format("2006-01-02")

		if err := w.Write([]string{r.Name, dateStr, desc, r.HTMLURL}); err != nil {
			fatal(err)
		}
	}

	if err := w.Error(); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "ERROR:", err)
	os.Exit(1)
}

// listOwnedRepos lists repos you own using /user/repos?type=owner and paginates via Link headers.
func listOwnedRepos(ctx context.Context, client *http.Client, token string) ([]Repo, error) {
	u, _ := url.Parse(apiBase + "/user/repos")
	q := u.Query()
	q.Set("per_page", "100")
	q.Set("type", "owner")
	// Optional: sort by name for stable output
	q.Set("sort", "full_name")
	q.Set("direction", "asc")
	u.RawQuery = q.Encode()

	var out []Repo
	next := u.String()

	for next != "" {
		var page []Repo
		resp, body, err := doGET(ctx, client, token, next)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("decode repos: %w", err)
		}
		out = append(out, page...)

		next = parseNextLink(resp.Header.Get("Link"))
	}

	return out, nil
}

// firstCommitDate finds the oldest commit date on the given branch.
// Technique: request commits with per_page=1, then follow Link rel="last" to jump to the oldest. :contentReference[oaicite:2]{index=2}
func firstCommitDate(ctx context.Context, client *http.Client, token, owner, repo, branch string) (time.Time, error) {
	baseURL := fmt.Sprintf("%s/repos/%s/%s/commits", apiBase, url.PathEscape(owner), url.PathEscape(repo))
	u, _ := url.Parse(baseURL)
	q := u.Query()
	q.Set("per_page", "1")
	if branch != "" {
		q.Set("sha", branch)
	}
	u.RawQuery = q.Encode()

	// First request: newest commit, but we want the Link header to find rel="last".
	resp, body, err := doGET(ctx, client, token, u.String())
	if err != nil {
		return time.Time{}, err
	}

	var items []CommitListItem
	if err := json.Unmarshal(body, &items); err != nil {
		return time.Time{}, fmt.Errorf("decode commits: %w", err)
	}
	if len(items) == 0 {
		return time.Time{}, errors.New("no commits found")
	}

	// If there is no pagination link, there is only 1 page => this commit is both newest and oldest.
	lastURL := parseRelLink(resp.Header.Get("Link"), "last")
	if lastURL == "" {
		return pickCommitDate(items[0]), nil
	}

	// Fetch the "last" page (with per_page=1, it should contain the single oldest commit).
	_, body2, err := doGET(ctx, client, token, lastURL)
	if err != nil {
		return time.Time{}, err
	}

	var lastItems []CommitListItem
	if err := json.Unmarshal(body2, &lastItems); err != nil {
		return time.Time{}, fmt.Errorf("decode last commits page: %w", err)
	}
	if len(lastItems) == 0 {
		return time.Time{}, errors.New("no commits found on last page")
	}

	return pickCommitDate(lastItems[0]), nil
}

func pickCommitDate(item CommitListItem) time.Time {
	// Prefer author date; fall back to committer date.
	if !item.Commit.Author.Date.IsZero() {
		return item.Commit.Author.Date
	}
	return item.Commit.Committer.Date
}

func doGET(ctx context.Context, client *http.Client, token, urlStr string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, nil, err
	}

	// GitHub REST API headers (recommended): :contentReference[oaicite:3]{index=3}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", apiVerHdr)

	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Try to surface GitHub API error message if present.
		var ghErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &ghErr)
		if ghErr.Message != "" {
			return resp, body, fmt.Errorf("GET %s: %s (%d)", urlStr, ghErr.Message, resp.StatusCode)
		}
		return resp, body, fmt.Errorf("GET %s: HTTP %d", urlStr, resp.StatusCode)
	}

	return resp, body, nil
}

// parseNextLink returns the URL for rel="next" if present.
func parseNextLink(linkHeader string) string {
	return parseRelLink(linkHeader, "next")
}

// parseRelLink extracts a specific rel URL from GitHub-style Link headers.
func parseRelLink(linkHeader, rel string) string {
	// Example:
	// <https://api.github.com/user/repos?per_page=100&page=2>; rel="next", <...page=5>; rel="last"
	if linkHeader == "" {
		return ""
	}

	parts := strings.Split(linkHeader, ",")
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if !strings.Contains(p, `rel="`+rel+`"`) {
			continue
		}
		start := strings.Index(p, "<")
		end := strings.Index(p, ">")
		if start == -1 || end == -1 || end <= start+1 {
			continue
		}
		return p[start+1 : end]
	}
	return ""
}

// (Optional helper) Extract page= from a URL (not used directly, but handy for debugging).
func pageParam(u string) (int, bool) {
	uu, err := url.Parse(u)
	if err != nil {
		return 0, false
	}
	v := uu.Query().Get("page")
	if v == "" {
		return 0, false
	}
	i, err := strconv.Atoi(v)
	return i, err == nil
}
