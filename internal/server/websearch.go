package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"

	"html"

	"github.com/kstrlai/agent/internal/config"
)

var (
	webSearchTool = mustTool("web_search", "Search the web for current information. Returns titles, URLs and snippets.",
		`{"type":"object","properties":{"query":{"type":"string","description":"What to search for"}},"required":["query"]}`)
	webFetchTool = mustTool("web_fetch", "Fetch a web page and return its text.",
		`{"type":"object","properties":{"url":{"type":"string","description":"The full http or https URL"}},"required":["url"]}`)
)

func mustTool(name, desc, schema string) json.RawMessage {
	b, err := functionTool(name, desc, json.RawMessage(schema))
	if err != nil {
		panic(err)
	}
	return b
}

type searchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

func searchReady() bool {
	s := config.Load()
	return !s.Offline && s.SearchProvider != "" && (s.SearchKey != "" || s.SearchProvider == "searxng")
}

// webSearch queries the provider chosen in Settings.
func webSearch(ctx context.Context, query string) ([]searchResult, error) {
	st := config.Load()
	if st.Offline {
		return nil, errors.New("web access is turned off in Settings")
	}
	if strings.TrimSpace(query) == "" {
		return nil, errors.New("empty search query")
	}
	if !searchReady() {
		return nil, errors.New("no web search provider is set up in Settings")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var req *http.Request
	var err error
	switch st.SearchProvider {
	case "searxng":
		req, err = http.NewRequestWithContext(ctx, "GET", strings.TrimRight(st.SearchURL, "/")+"/search?format=json&q="+url.QueryEscape(query), nil)
	case "brave":
		if req, err = http.NewRequestWithContext(ctx, "GET", "https://api.search.brave.com/res/v1/web/search?count=8&q="+url.QueryEscape(query), nil); err == nil {
			req.Header.Set("X-Subscription-Token", st.SearchKey)
		}
	case "ollama":
		b, _ := json.Marshal(map[string]any{"query": query, "max_results": 8})
		if req, err = http.NewRequestWithContext(ctx, "POST", "https://ollama.com/api/web_search", bytes.NewReader(b)); err == nil {
			req.Header.Set("Authorization", "Bearer "+st.SearchKey)
			req.Header.Set("Content-Type", "application/json")
		}
	}
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("web search failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("the search provider replied %s", resp.Status)
	}
	type item struct{ Title, URL, Content, Description string }
	var out struct {
		Results []item
		Web     struct{ Results []item }
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, errors.New("the search provider sent an unreadable reply (SearXNG needs its JSON format enabled)")
	}
	res := []searchResult{}
	for _, i := range append(out.Results, out.Web.Results...) {
		if len(res) == 8 {
			break
		}
		sn := []rune(htmlText(first(i.Content, i.Description)))
		res = append(res, searchResult{htmlText(i.Title), i.URL, string(sn[:min(len(sn), 600)])})
	}
	return res, nil
}

func searchText(rs []searchResult) string {
	if len(rs) == 0 {
		return "No results."
	}
	var b strings.Builder
	for i, r := range rs {
		fmt.Fprintf(&b, "[%d] %s\n%s\n%s\n\n", i+1, r.Title, r.URL, r.Snippet)
	}
	return strings.TrimSpace(b.String())
}

// publicOnly refuses connections to private addresses. The model chooses what
// to fetch, so without this a page could steer it at services on the user's
// machine or network. Checking at connect time also covers DNS tricks.
var publicOnly = &http.Client{
	Timeout: 20 * time.Second,
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{Timeout: 10 * time.Second, Control: func(_, addr string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(addr)
			if err != nil {
				return err
			}
			if !isPublic(ap.Addr()) && !isProxy(ap) {
				return fmt.Errorf("refusing to fetch a private address")
			}
			return nil
		}}).DialContext,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many redirects")
		}
		return checkURL(req.URL)
	},
}

func isPublic(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(a)
}

// isProxy allows the configured HTTP proxy, which is often on a private address.
func isProxy(ap netip.AddrPort) bool {
	u, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: "example.com"}})
	if err != nil || u == nil {
		return false
	}
	ips, err := net.LookupIP(u.Hostname())
	if err != nil {
		return false
	}
	for _, ip := range ips {
		if a, ok := netip.AddrFromSlice(ip); ok && a.Unmap() == ap.Addr().Unmap() && u.Port() == fmt.Sprint(ap.Port()) {
			return true
		}
	}
	return false
}

// checkURL rejects what the dialer cannot see when a proxy does the resolving.
func checkURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("only http and https URLs can be fetched")
	}
	h := u.Hostname()
	if a, err := netip.ParseAddr(h); (err == nil && !isPublic(a)) || localName(h) || !strings.Contains(h, ".") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return errors.New("refusing to fetch a private address")
	}
	return nil
}

var (
	dropRE  = regexp.MustCompile(`(?is)<(script|style|noscript|svg|head|nav|footer|template)\b.*?</(script|style|noscript|svg|head|nav|footer|template)>|<!--.*?-->`)
	breakRE = regexp.MustCompile(`(?i)</?(p|div|br|li|tr|h[1-6]|section|article|pre|ul|ol|table|blockquote)\b[^>]*>`)
	tagRE   = regexp.MustCompile(`(?s)<[^>]*>`)
	spaceRE = regexp.MustCompile(`[ \t\r\f\x{a0}]+`)
	blankRE = regexp.MustCompile(`\n\s*\n+`)
	titleRE = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
)

func htmlText(s string) string {
	s = breakRE.ReplaceAllString(dropRE.ReplaceAllString(s, " "), "\n")
	s = html.UnescapeString(tagRE.ReplaceAllString(s, ""))
	return strings.TrimSpace(blankRE.ReplaceAllString(spaceRE.ReplaceAllString(s, " "), "\n\n"))
}

const maxFetchText = 12000

// webFetch returns a page's title and readable text.
func webFetch(ctx context.Context, raw string) (string, error) {
	if config.Load().Offline {
		return "", errors.New("web access is turned off in Settings")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", errors.New("invalid URL")
	}
	if err := checkURL(u); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; corral/"+config.Version+")")
	resp, err := publicOnly.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("the site replied %s", resp.Status)
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "" && !strings.HasPrefix(ct, "text/") && !strings.Contains(ct, "json") && !strings.Contains(ct, "xml") {
		return "", fmt.Errorf("cannot read content of type %s", ct)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	text := string(b)
	if strings.Contains(ct, "html") {
		title := ""
		if m := titleRE.FindStringSubmatch(text); m != nil {
			title = htmlText(m[1]) + "\n\n"
		}
		text = title + htmlText(text)
	}
	if r := []rune(text); len(r) > maxFetchText {
		text = string(r[:maxFetchText]) + "\n[truncated]"
	}
	return strings.ToValidUTF8(text, ""), nil
}
