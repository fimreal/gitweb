package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/fimreal/gitweb/internal/registry"
)

const ownerTokenHeader = "X-Gitweb-Owner-Token"

type siteRecord struct {
	PathID    string    `json:"pathid"`
	GitURL    string    `json:"git_url"`
	Ref       string    `json:"ref"`
	Provider  string    `json:"provider"`
	Hidden    bool      `json:"hidden"`
	CreatedAt time.Time `json:"created_at"`
	Editable  bool      `json:"editable"`
	Deletable bool      `json:"deletable"`
	ExpiresAt time.Time `json:"expires_at"`
}

type siteListResponse struct {
	Sites  []siteRecord `json:"sites"`
	Total  *int         `json:"total"`
	Offset *int         `json:"offset"`
}

type siteCommand struct {
	client *http.Client
	server string
	token  string
	stdout io.Writer
	stderr io.Writer
}

func runSiteCommand(name string, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("gitweb "+name, flag.ContinueOnError)
	// Never echo parser errors: malformed arguments may contain credentials.
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	serverURL := fs.String("server", "", "gitweb server URL (GITWEB_SERVER or http://localhost:8080)")
	tokenFile := fs.String("token-file", "", "private owner token file (GITWEB_OWNER_TOKEN_FILE)")
	var jsonOutput, mine bool
	var gitURL, ref, hidden string
	usage := "Usage: gitweb " + name + " [flags]"
	if name != "list" {
		usage += " <pathid>"
	}
	switch name {
	case "list":
		fs.BoolVar(&jsonOutput, "json", false, "print all results as a JSON array")
		fs.BoolVar(&mine, "mine", false, "list owned sites including hidden sites; default: all public sites, ignoring owner credentials")
	case "patch", "edit":
		fs.StringVar(&gitURL, "git-url", "", "new git repository URL")
		fs.StringVar(&ref, "ref", "", "new branch or tag ref")
		fs.StringVar(&hidden, "hidden", "", "set visibility: true or false")
	case "delete":
	default:
		return 2
	}
	if err := fs.Parse(args); err == flag.ErrHelp {
		fmt.Fprintln(stdout, usage)
		fs.SetOutput(stdout)
		fs.PrintDefaults()
		fmt.Fprintln(stdout, "Owner credential: use GITWEB_OWNER_TOKEN or a private token file. Changes require ownership and expire after 12 hours.")
		return 0
	} else if err != nil || (name == "list" && fs.NArg() != 0) || (name != "list" && (fs.NArg() != 1 || !registry.IsValidPathID(fs.Arg(0)))) {
		fmt.Fprintln(stderr, usage, "(see --help)")
		return 2
	}
	if name == "patch" || name == "edit" {
		if (hidden != "" && hidden != "true" && hidden != "false") || (gitURL == "" && ref == "" && hidden == "") {
			fmt.Fprintln(stderr, "gitweb: specify --git-url, --ref or --hidden true|false")
			return 2
		}
	}
	server := *serverURL
	if server == "" {
		server = getenv("GITWEB_SERVER")
	}
	if server == "" {
		server = "http://localhost:8080"
	}
	u, err := url.Parse(server)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.ForceQuery || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		fmt.Fprintln(stderr, "gitweb: invalid server URL")
		return 2
	}
	server = strings.TrimRight(server, "/")
	// API clients must use the final server address. Never replay a custom
	// credential header or a mutation body on a redirect.
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c := siteCommand{client: client, server: server, stdout: stdout, stderr: stderr}
	if name != "list" || mine {
		c.token, err = readOwnerToken(*tokenFile, getenv)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	switch name {
	case "list":
		return c.list(mine, jsonOutput)
	case "patch", "edit":
		body := map[string]any{}
		if gitURL != "" {
			body["git_url"] = gitURL
		}
		if ref != "" {
			body["ref"] = ref
		}
		if hidden != "" {
			body["hidden"] = hidden == "true"
		}
		return c.request(http.MethodPatch, "/api/sites/"+url.PathEscape(fs.Arg(0)), body, nil)
	case "delete":
		return c.request(http.MethodDelete, "/api/sites/"+url.PathEscape(fs.Arg(0)), nil, nil)
	default:
		return 2
	}
}

func readOwnerToken(tokenFile string, getenv func(string) string) (string, error) {
	token := getenv("GITWEB_OWNER_TOKEN")
	if tokenFile == "" {
		tokenFile = getenv("GITWEB_OWNER_TOKEN_FILE")
	}
	if tokenFile != "" {
		info, err := os.Lstat(tokenFile)
		if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
			return "", errors.New("gitweb: owner token file must be a private regular file (permissions 0600 or stricter)")
		}
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", errors.New("gitweb: cannot read owner token file")
		}
		fileToken := strings.TrimSpace(string(b))
		if token != "" && token != fileToken {
			return "", errors.New("gitweb: owner token sources disagree")
		}
		token = fileToken
	}
	if token == "" {
		return "", errors.New("gitweb: this operation requires GITWEB_OWNER_TOKEN or a private owner token file")
	}
	return token, nil
}

func (c siteCommand) request(method, endpoint string, body any, page *siteListResponse) int {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			fmt.Fprintln(c.stderr, "gitweb: could not encode request")
			return 1
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.server+endpoint, reader)
	if err != nil {
		fmt.Fprintln(c.stderr, "gitweb: invalid request")
		return 1
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set(ownerTokenHeader, c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		fmt.Fprintln(c.stderr, "gitweb: request failed")
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		fmt.Fprintln(c.stderr, "gitweb: server authentication required; sign in to the server first")
		return 1
	}
	if resp.StatusCode == http.StatusForbidden {
		fmt.Fprintln(c.stderr, "gitweb: owner credential rejected or site is not owned by this token (HTTP 403)")
		return 1
	}
	if resp.StatusCode == http.StatusGone {
		fmt.Fprintln(c.stderr, "gitweb: the 12-hour edit/delete window has expired (HTTP 410)")
		return 1
	}
	if resp.StatusCode == http.StatusNotFound {
		fmt.Fprintln(c.stderr, "gitweb: site not found (HTTP 404)")
		return 1
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(c.stderr, "gitweb: server request failed (HTTP %d)\n", resp.StatusCode)
		return 1
	}
	if page != nil {
		const maxPage = 4 << 20
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxPage+1))
		if err != nil || len(data) > maxPage || (json.Unmarshal(data, page) != nil && json.Unmarshal(data, &page.Sites) != nil) || page.Sites == nil {
			fmt.Fprintln(c.stderr, "gitweb: invalid site list response")
			return 1
		}
	}
	return 0
}

func (c siteCommand) list(mine, jsonOutput bool) int {
	sites := make([]siteRecord, 0)
	for {
		offset := len(sites)
		endpoint := fmt.Sprintf("/api/sites?offset=%d&limit=100", offset)
		if mine {
			endpoint = "/api/sites?mine=1"
		}
		var page siteListResponse
		if code := c.request(http.MethodGet, endpoint, nil, &page); code != 0 {
			return code
		}
		if page.Offset != nil && *page.Offset != offset {
			fmt.Fprintln(c.stderr, "gitweb: unexpected site list offset")
			return 1
		}
		sites = append(sites, page.Sites...)
		if page.Total == nil || len(sites) >= *page.Total {
			break
		}
		if mine || len(page.Sites) == 0 || len(sites) > 1000000 {
			fmt.Fprintln(c.stderr, "gitweb: incomplete site list")
			return 1
		}
	}
	if jsonOutput {
		if err := json.NewEncoder(c.stdout).Encode(sites); err != nil {
			return 1
		}
		return 0
	}
	fmt.Fprintln(c.stdout, "PATHID\tGIT URL\tREF\tHIDDEN\tCREATED AT\tEDITABLE\tDELETABLE\tEXPIRES AT")
	for _, site := range sites {
		fmt.Fprintf(c.stdout, "%s\t%s\t%s\t%t\t%s\t%t\t%t\t%s\n", site.PathID, site.GitURL, site.Ref, site.Hidden, site.CreatedAt.Format(time.RFC3339), site.Editable, site.Deletable, site.ExpiresAt.Format(time.RFC3339))
	}
	return 0
}
