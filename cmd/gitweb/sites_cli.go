package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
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
	Sites []siteRecord `json:"sites"`
}

type siteCommand struct {
	client *http.Client
	server string
	token  string
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
}

func runSiteCommand(name string, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if name == "edit" {
		name = "patch"
	}
	fs := flag.NewFlagSet("gitweb "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverURL := fs.String("server", "", "gitweb server URL (or GITWEB_SERVER)")
	tokenFile := fs.String("token-file", "", "read owner token from a local file (or GITWEB_OWNER_TOKEN_FILE)")
	jsonOutput := fs.Bool("json", false, "print list response as JSON")
	mine := fs.Bool("mine", false, "list sites owned by the supplied owner token, including hidden sites")
	gitURL := fs.String("git-url", "", "new git repository URL")
	ref := fs.String("ref", "", "new branch or tag ref")
	hidden := fs.String("hidden", "", "set visibility: true or false")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: gitweb %s [flags]", name)
		if name == "patch" || name == "delete" {
			fmt.Fprint(stderr, " <pathid>")
		}
		fmt.Fprintln(stderr)
		fs.PrintDefaults()
		fmt.Fprintln(stderr, "Owner credential: GITWEB_OWNER_TOKEN or --token-file / GITWEB_OWNER_TOKEN_FILE. Never pass it as a flag.")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if name == "patch" || name == "delete" {
		if fs.NArg() != 1 {
			fs.Usage()
			return 2
		}
	} else if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	if (*hidden != "" && *hidden != "true" && *hidden != "false") || (name == "patch" && *gitURL == "" && *ref == "" && *hidden == "") {
		fs.Usage()
		return 2
	}
	server := *serverURL
	if server == "" {
		server = getenv("GITWEB_SERVER")
	}
	if server == "" {
		server = "http://localhost:8080"
	}
	u, err := url.Parse(server)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		fmt.Fprintln(stderr, "gitweb: invalid server URL")
		return 2
	}
	server = strings.TrimRight(server, "/")
	token := getenv("GITWEB_OWNER_TOKEN")
	if *tokenFile == "" {
		*tokenFile = getenv("GITWEB_OWNER_TOKEN_FILE")
	}
	if *tokenFile != "" {
		info, err := os.Lstat(*tokenFile)
		if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
			fmt.Fprintln(stderr, "gitweb: owner token file must be a private regular file (permissions 0600 or stricter)")
			return 2
		}
		if abs, err := filepath.Abs(*tokenFile); err == nil {
			*tokenFile = abs
		}
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintln(stderr, "gitweb: cannot read owner token file")
			return 2
		}
		fileToken := strings.TrimSpace(string(b))
		if token != "" && token != fileToken {
			fmt.Fprintln(stderr, "gitweb: owner token sources disagree")
			return 2
		}
		token = fileToken
	}
	c := siteCommand{client: &http.Client{Timeout: 15 * time.Second}, server: server, token: token, stdout: stdout, stderr: stderr}
	switch name {
	case "list":
		return c.list(*mine, *jsonOutput)
	case "patch":
		body := map[string]any{}
		if *gitURL != "" {
			body["git_url"] = *gitURL
		}
		if *ref != "" {
			body["ref"] = *ref
		}
		if *hidden != "" {
			body["hidden"] = *hidden == "true"
		}
		return c.request(http.MethodPatch, "/api/sites/"+url.PathEscape(fs.Arg(0)), body, false)
	case "delete":
		return c.request(http.MethodDelete, "/api/sites/"+url.PathEscape(fs.Arg(0)), nil, false)
	default:
		return 2
	}
}

func (c siteCommand) request(method, endpoint string, body any, allowEmpty bool) int {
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
	_, _ = io.Copy(io.Discard, resp.Body)
	return 0
}

func (c siteCommand) list(mine, jsonOutput bool) int {
	endpoint := "/api/sites"
	if mine {
		if c.token == "" {
			fmt.Fprintln(c.stderr, "gitweb: --mine requires GITWEB_OWNER_TOKEN or an owner token file")
			return 2
		}
		endpoint += "?mine=1"
	}
	req, err := http.NewRequest(http.MethodGet, c.server+endpoint, nil)
	if err != nil {
		fmt.Fprintln(c.stderr, "gitweb: invalid request")
		return 1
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
		fmt.Fprintln(c.stderr, "gitweb: owner credential rejected (HTTP 403)")
		return 1
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(c.stderr, "gitweb: server request failed (HTTP %d)\n", resp.StatusCode)
		return 1
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		fmt.Fprintln(c.stderr, "gitweb: invalid site list response")
		return 1
	}
	var sites []siteRecord
	if err := json.Unmarshal(data, &sites); err != nil {
		var result siteListResponse
		if err := json.Unmarshal(data, &result); err != nil {
			fmt.Fprintln(c.stderr, "gitweb: invalid site list response")
			return 1
		}
		sites = result.Sites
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
