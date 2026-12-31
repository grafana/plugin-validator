package brokenlinks

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/metadata"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/readme"
)

var (
	relativeLink = &analysis.Rule{Name: "relative-link", Severity: analysis.Error}
	brokenLink   = &analysis.Rule{Name: "broken-link", Severity: analysis.Warning}
)

var mdLinks = regexp.MustCompile(`\[.+?\]\((.+?)\)`)

// isGitHubURL checks if the URL is a GitHub URL
func isGitHubURL(urlStr string) bool {
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return false
	}
	return strings.ToLower(parsedURL.Hostname()) == "github.com"
}

// isOwnCatalogURL reports whether urlStr points at the plugin's own page on the Grafana catalog.
// Those pages do not exist until the plugin is published, so fetching them would flag a
// first release.
func isOwnCatalogURL(urlStr, pluginID string) bool {
	if pluginID == "" {
		return false
	}
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsedURL.Hostname())
	if host != "grafana.com" && host != "www.grafana.com" {
		return false
	}
	path := strings.ToLower(strings.TrimSuffix(parsedURL.Path, "/"))
	for _, prefix := range []string{"/grafana/plugins/", "/plugins/"} {
		own := prefix + strings.ToLower(pluginID)
		if path == own || strings.HasPrefix(path, own+"/") {
			return true
		}
	}
	return false
}

var Analyzer = &analysis.Analyzer{
	Name:     "brokenlinks",
	Requires: []*analysis.Analyzer{metadata.Analyzer, readme.Analyzer},
	Run:      run,
	Rules:    []*analysis.Rule{relativeLink, brokenLink},
	ReadmeInfo: analysis.ReadmeInfo{
		Name:        "Broken Links",
		Description: "Detects if any URL doesn't resolve to a valid location.",
	},
}

type contextURL struct {
	context string
	url     string
}

func run(pass *analysis.Pass) (interface{}, error) {
	metadataBody, ok := pass.ResultOf[metadata.Analyzer].([]byte)
	if !ok {
		return nil, nil
	}

	readmeResult, ok := pass.ResultOf[readme.Analyzer].([]byte)
	if !ok {
		return nil, nil
	}

	var urls []contextURL

	var data metadata.Metadata
	if err := json.Unmarshal(metadataBody, &data); err != nil {
		return nil, err
	}

	if data.Info.Author.URL != "" {
		urls = append(urls, contextURL{
			context: "plugin.json",
			url:     data.Info.Author.URL,
		})
	}

	for _, link := range data.Info.Links {
		urls = append(urls, contextURL{
			context: "plugin.json",
			url:     link.URL,
		})
	}

	matches := mdLinks.FindAllSubmatch(readmeResult, -1)

	for _, m := range matches {
		path := string(m[1])

		if strings.HasPrefix(path, "#") {
			// Named anchors are allowed, but not checked.
			continue
		}

		// Strip optional alt text for images, e.g. ![image](./path/to/image "alt text").
		fields := strings.Fields(path)
		if len(fields) > 0 {
			path = fields[0]
		}

		if strings.HasPrefix(path, "mailto:") {
			continue
		}

		if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
			urls = append(urls, contextURL{
				context: "README.md",
				url:     path,
			})
		} else {
			pass.ReportResult(pass.AnalyzerName, relativeLink, fmt.Sprintf("README.md: convert relative link to absolute: %s", path), "README.md contains relative links. These links will not work on the Grafana plugin's catalog. Convert them to absolute links. (starting with https://)")
		}
	}

	type urlstatus struct {
		url     string
		status  string
		context string
	}

	brokenCh := make(chan urlstatus)

	urls = slices.DeleteFunc(urls, func(u contextURL) bool {
		return isOwnCatalogURL(u.url, data.ID)
	})

	var wg sync.WaitGroup
	wg.Add(len(urls))

	for _, u := range urls {
		go func(url contextURL) {
			defer wg.Done()

			req, err := http.NewRequest("GET", url.url, nil)
			if err != nil {
				brokenCh <- urlstatus{url: url.url, status: err.Error(), context: url.context}
				return
			}
			req.Header.Add(
				"User-Agent",
				"Mozilla/5.0 (X11; Linux x86_64; rv:108.0) Gecko/20100101 Firefox/108.0",
			)

			// Add GitHub token authentication for GitHub URLs to avoid rate limiting
			if isGitHubURL(url.url) {
				if token := os.Getenv("GITHUB_TOKEN"); token != "" {
					req.Header.Add("Authorization", fmt.Sprintf("Bearer %s", token))
				}
			}

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				brokenCh <- urlstatus{url: url.url, status: err.Error(), context: url.context}
				return
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				// Rate limits and server errors are about the site, not the link.
				if resp.StatusCode == http.StatusTooManyRequests ||
					resp.StatusCode >= http.StatusInternalServerError {
					return
				}
				brokenCh <- urlstatus{url: url.url, status: resp.Status, context: url.context}
			}
		}(u)
	}

	go func() {
		wg.Wait()
		close(brokenCh)
	}()

	reportCount := 0
	for link := range brokenCh {
		brokenLink.Severity = analysis.Warning
		pass.ReportResult(
			pass.AnalyzerName,
			brokenLink,
			fmt.Sprintf("%s: possible broken link: %s (%s)", link.context, link.url, link.status),
			"README.md might contain broken links. Check that all links are valid and publicly accessible.",
		)
		reportCount++
	}
	if reportCount == 0 && brokenLink.ReportAll {
		brokenLink.Severity = analysis.OK
		pass.ReportResult(pass.AnalyzerName, brokenLink, "README.md All links pass", "")
	}

	return nil, nil
}
