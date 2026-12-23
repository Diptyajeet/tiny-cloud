package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/api"
	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/secrets"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

// login is what "tcloud login" remembers.
type login struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	CA    string `json:"ca,omitempty"` // PEM, for a control plane with its own authority
}

func loginFile() (string, error) {
	if p := os.Getenv("TCLOUD_CONFIG"); p != "" {
		return p, nil
	}
	d, err := os.UserConfigDir()
	return filepath.Join(d, "tcloud", "login.json"), err
}

type client struct {
	login
	http *http.Client
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

func newClient(l login) (*client, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	if l.CA != "" {
		p := x509.NewCertPool()
		if !p.AppendCertsFromPEM([]byte(l.CA)) {
			return nil, errors.New("the stored certificate is invalid; run \"tcloud login\" again")
		}
		t.TLSClientConfig = &tls.Config{RootCAs: p, MinVersion: tls.VersionTLS12}
	}
	// The control plane never redirects, and the token is only meant for it.
	stay := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client{l, &http.Client{Transport: bearer{l.Token, t}, CheckRedirect: stay}}, nil
}

func connect() (*client, error) {
	p, err := loginFile()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, errors.New("not logged in; run \"tcloud login <url>\" first")
	}
	var l login
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("%s is damaged; run \"tcloud login\" again", p)
	}
	return newClient(l)
}

func (c *client) call(method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.explain(wire.Call(ctx, c.http, method, c.URL+path, in, out))
}

func (c *client) explain(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("cannot reach the control plane at %s: %w. Is \"tcloud server\" running?", c.URL, ue.Err)
	}
	return err
}

func (c *client) stream(path string, w io.Writer) error {
	ctx, cancel := daemonContext()
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return c.explain(err)
	}
	if err := wire.CheckResponse(resp); err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	if ctx.Err() != nil {
		return nil // Ctrl-C ends a follow normally
	}
	return err
}

func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

// dirSource lets the CLI use the same detection as the server.
type dirSource string

func (d dirSource) Files() ([]string, error) {
	ents, err := os.ReadDir(string(d))
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out, err
}
func (d dirSource) Read(n string) ([]byte, error) { return os.ReadFile(filepath.Join(string(d), n)) }

func localName() (string, error) {
	b, err := os.ReadFile(build.ConfigFile)
	if err != nil {
		return "", errors.New("name the app, or run this in a directory with a tcloud.yaml")
	}
	c, err := build.ParseConfig(b)
	if err == nil && c.Name == "" {
		err = errors.New("no name")
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", build.ConfigFile, err)
	}
	return c.Name, nil
}

// appArg takes the app from the arguments, or from tcloud.yaml.
func appArg(rest []string, wantAfter int) (app string, after []string, err error) {
	if len(rest) > wantAfter {
		app, after = rest[0], rest[1:]
		if len(after) > wantAfter {
			return "", nil, fmt.Errorf("unexpected argument %q", after[wantAfter])
		}
	} else {
		if app, err = localName(); err != nil {
			return "", nil, err
		}
		after = rest
	}
	if !build.ValidName(app) {
		return "", nil, fmt.Errorf("%q is not a valid app name", app)
	}
	return app, after, nil
}

func dirName() string {
	d, err := os.Getwd()
	if err != nil {
		return "app"
	}
	return nodeName(filepath.Base(d))
}

func cmdInit(args []string) error {
	f := flags("init")
	name := f.String("name", "", "app name (default: the directory's name)")
	if _, err := parse(f, args); err != nil {
		return err
	}
	_, err := os.Stat(build.ConfigFile)
	exists := err == nil
	if exists && *name != "" {
		return fmt.Errorf("%s already exists; change the name there", build.ConfigFile)
	}
	if *name == "" {
		*name = strings.TrimPrefix(dirName(), "node-")
	}
	c, p, err := build.Detect(dirSource("."), *name)
	if err != nil {
		return err
	}
	for _, l := range build.Describe(c, p) {
		fmt.Println(l)
	}
	if exists {
		fmt.Println("Kept the existing " + build.ConfigFile)
	} else {
		b, err := c.Marshal()
		if err != nil {
			return err
		}
		if err := os.WriteFile(build.ConfigFile, b, 0o644); err != nil {
			return err
		}
		fmt.Println("Wrote " + build.ConfigFile)
	}
	cl, err := connect()
	if err != nil || !inGit() {
		fmt.Println("Next: \"git init\" and commit, \"tcloud login <url>\", then \"tcloud deploy\".")
		return nil
	}
	// Only this repository's own configuration is touched.
	if err := gitRun("remote", "add", "tcloud", cl.gitURL(c.Name)); err != nil {
		if err := gitRun("remote", "set-url", "tcloud", cl.gitURL(c.Name)); err != nil {
			return err
		}
	}
	h, err := helper()
	if err != nil {
		return err
	}
	if err := gitRun("config", "--local", "credential."+cl.URL+".helper", h); err != nil {
		return err
	}
	fmt.Println("Added the git remote \"tcloud\". Commit your changes, then run \"git push tcloud main\" or \"tcloud deploy\".")
	return nil
}

func inGit() bool { return exec.Command("git", "rev-parse", "--git-dir").Run() == nil }

func gitRun(args ...string) error {
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(out)))
	}
	return nil
}

func (c *client) gitURL(app string) string { return c.URL + "/git/" + app + ".git" }

// helper is the command git runs to ask for the token. Git hands it to a
// shell, so the path is quoted.
func helper() (string, error) {
	p, err := self()
	return "!'" + strings.ReplaceAll(filepath.ToSlash(p), "'", `'\''`) + "' git-credential", err
}

// gitCredential answers git, so the token is in no URL, argument or git file.
func gitCredential(args []string) int {
	if len(args) != 1 || args[0] != "get" {
		return 0
	}
	in := map[string]string{}
	for sc := bufio.NewScanner(os.Stdin); sc.Scan(); {
		k, v, _ := strings.Cut(sc.Text(), "=")
		in[k] = v
	}
	c, err := connect()
	if err != nil {
		return 1
	}
	u, err := url.Parse(c.URL)
	if err != nil || in["host"] != u.Host || in["protocol"] != u.Scheme {
		return 0 // never give the token to another server
	}
	fmt.Printf("username=tcloud\npassword=%s\n", c.Token)
	return 0
}

func cmdLogin(args []string) error {
	f := flags("login")
	tokenFile := f.String("token-file", "", "read the token from a file instead of the terminal")
	ca := f.String("ca", "", "certificate of the control plane's authority, when it uses HTTPS")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return errors.New("usage: tcloud login <url>, for example http://127.0.0.1:7070")
	}
	u, err := url.Parse(strings.TrimRight(rest[0], "/"))
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%q is not a URL like http://127.0.0.1:7070", rest[0])
	}
	if h := u.Hostname(); u.Scheme == "http" && h != "localhost" && h != "127.0.0.1" && h != "::1" {
		return errors.New("a token must not be sent over plain HTTP to another machine; use https")
	}
	l := login{URL: u.String()}
	if *ca != "" {
		b, err := os.ReadFile(*ca)
		if err != nil {
			return err
		}
		l.CA = string(b)
	}
	in := io.Reader(os.Stdin)
	if *tokenFile != "" {
		t, err := os.Open(*tokenFile)
		if err != nil {
			return err
		}
		defer t.Close()
		in = t
	} else {
		fmt.Fprint(os.Stderr, "Token (the server's admin.token file): ")
	}
	line, _ := bufio.NewReader(in).ReadString('\n')
	if l.Token = strings.TrimSpace(line); l.Token == "" {
		return errors.New("no token given")
	}
	c, err := newClient(l)
	if err != nil {
		return err
	}
	if err := c.call(http.MethodGet, "/v1/apps", nil, nil); err != nil {
		return err
	}
	p, err := loginFile()
	if err != nil {
		return err
	}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, b, 0o600), os.Chmod(p, 0o600)); err != nil {
		return err
	}
	fmt.Println("Logged in to " + l.URL)
	return nil
}

func cmdDeploy(args []string) error {
	f := flags("deploy")
	js := f.Bool("json", false, "print the result as JSON")
	if _, err := parse(f, args); err != nil {
		return err
	}
	c, err := connect()
	if err != nil {
		return err
	}
	if !inGit() {
		return errors.New("this is not a git repository; run \"git init\", then add and commit your files")
	}
	app, err := localName()
	if err != nil {
		return err
	}
	head, err := exec.Command("git", "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		return errors.New("there is no commit yet; run \"git add .\" and \"git commit\"")
	}
	if out, _ := exec.Command("git", "status", "--porcelain").Output(); len(out) > 0 {
		fmt.Fprintln(os.Stderr, "Note: uncommitted changes are not part of this deploy.")
	}
	h, err := helper()
	if err != nil {
		return err
	}
	push := exec.Command("git", "push", c.gitURL(app), "+HEAD:refs/heads/main")
	key := "credential." + c.URL + ".helper"
	push.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=", // ignore the user's other helpers
		"GIT_CONFIG_KEY_1="+key, "GIT_CONFIG_VALUE_1="+h, "GIT_CONFIG_KEY_2=http.sslCAInfo", "GIT_CONFIG_VALUE_2=")
	if c.CA != "" {
		t, err := os.CreateTemp("", "tcloud-ca-")
		if err != nil {
			return err
		}
		defer os.Remove(t.Name())
		if _, err := t.WriteString(c.CA); err != nil {
			return err
		}
		t.Close()
		push.Env = append(push.Env, "GIT_CONFIG_VALUE_2="+t.Name())
	} else {
		push.Env = append(push.Env, "GIT_CONFIG_COUNT=2")
	}
	var out strings.Builder
	push.Stdout, push.Stderr = os.Stderr, io.MultiWriter(os.Stderr, &out)
	if err := push.Run(); err != nil {
		return errors.New("git push failed, see above")
	}
	if strings.Contains(out.String(), "Everything up-to-date") {
		return fmt.Errorf("commit %.8s was already pushed; commit a change first", head)
	}
	var a api.App
	if err := c.call(http.MethodGet, "/v1/apps/"+app, nil, &a); err != nil {
		return err
	}
	if *js {
		if err := printJSON(a.Deploy); err != nil {
			return err
		}
	}
	if a.Deploy == nil || a.Deploy.Phase != store.Succeeded {
		return errSilent
	}
	return nil
}

func cmdApps(args []string) error {
	f := flags("apps")
	js := f.Bool("json", false, "print JSON")
	yes := f.Bool("yes", false, "delete without asking")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	c, err := connect()
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		if len(rest) != 2 || rest[0] != "rm" || !build.ValidName(rest[1]) {
			return errors.New("usage: tcloud apps [rm <app>]")
		}
		if !*yes && !confirm("Delete "+rest[1]+" with its releases and secrets? Volumes stay on their machine.") {
			return errors.New("cancelled")
		}
		if err := c.call(http.MethodDelete, "/v1/apps/"+rest[1], nil, nil); err != nil {
			return err
		}
		fmt.Println("Deleted " + rest[1])
		return nil
	}
	var apps []api.App
	if err := c.call(http.MethodGet, "/v1/apps", nil, &apps); err != nil {
		return err
	}
	if *js {
		return printJSON(apps)
	}
	if len(apps) == 0 {
		fmt.Println("No apps yet. Run \"tcloud init\" and \"tcloud deploy\" in a project.")
		return nil
	}
	rows := [][]string{{"APP", "RELEASE", "REPLICAS", "STATE", "URL"}}
	for _, a := range apps {
		rows = append(rows, []string{a.Name, strconv.Itoa(a.Release), fmt.Sprintf("%d/%d", a.Healthy, a.Replicas), state(a), a.URL})
	}
	table(rows)
	return nil
}

func confirm(q string) bool {
	fmt.Fprint(os.Stderr, q+" [y/N] ")
	l, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	l = strings.ToLower(strings.TrimSpace(l))
	return l == "y" || l == "yes"
}

func state(a api.App) string {
	switch {
	case a.Rolling != 0:
		return fmt.Sprintf("deploying release %d", a.Rolling)
	case a.Release == 0:
		return "not deployed"
	case a.Healthy >= a.Replicas:
		return "healthy"
	case a.Healthy > 0:
		return "degraded"
	}
	return "down"
}

func cmdStatus(args []string) error {
	f := flags("status")
	js := f.Bool("json", false, "print JSON")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	app, _, err := appArg(rest, 0)
	if err != nil {
		return err
	}
	c, err := connect()
	if err != nil {
		return err
	}
	var a api.App
	if err := c.call(http.MethodGet, "/v1/apps/"+app, nil, &a); err != nil {
		return err
	}
	if *js {
		return printJSON(a)
	}
	fmt.Printf("%s: %s, release %d, %d of %s healthy\n%s\n", a.Name, state(a), a.Release, a.Healthy, plural(a.Replicas, "replica"), a.URL)
	if a.Problem != "" {
		fmt.Println("Problem: " + a.Problem)
	}
	if a.LastCrash != "" {
		fmt.Println("Last crash: " + a.LastCrash)
	}
	if d := a.Deploy; d != nil {
		fmt.Printf("Last deploy: %s (%s)\n", d.Phase, d.Reason)
		if d.Error != "" {
			fmt.Println("  " + d.Error)
		}
		if d.Waiting != "" {
			fmt.Println("  Waiting: " + d.Waiting)
		}
	}
	if len(a.Instances) > 0 {
		rows := [][]string{{"", "", "", "", "", ""}, {"INSTANCE", "RELEASE", "NODE", "STATE", "CPU", "MEMORY"}}
		for _, i := range a.Instances {
			st := i.Phase
			if i.Phase == "ready" && !i.Healthy {
				st = "unhealthy"
			}
			rows = append(rows, []string{i.ID, strconv.Itoa(i.Release), i.Node, st, fmt.Sprintf("%.2f", i.CPU), fmt.Sprintf("%dMB", i.Memory>>20)})
		}
		table(rows)
	}
	return nil
}

func cmdLogs(args []string) error {
	f := flags("logs")
	follow := f.Bool("follow", false, "keep printing new output")
	tail := f.Int("tail", 100, "number of old lines per replica, -1 for all")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	app, _, err := appArg(rest, 0)
	if err != nil {
		return err
	}
	c, err := connect()
	if err != nil {
		return err
	}
	p := fmt.Sprintf("/v1/apps/%s/logs?tail=%d", app, *tail)
	if *follow {
		p += "&follow=1"
	}
	return c.stream(p, os.Stdout)
}

func cmdReleases(args []string) error {
	f := flags("releases")
	js := f.Bool("json", false, "print JSON")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	app, _, err := appArg(rest, 0)
	if err != nil {
		return err
	}
	c, err := connect()
	if err != nil {
		return err
	}
	var rs []api.Release
	if err := c.call(http.MethodGet, "/v1/apps/"+app+"/releases", nil, &rs); err != nil {
		return err
	}
	if *js {
		return printJSON(rs)
	}
	rows := [][]string{{"RELEASE", "COMMIT", "CREATED", "REASON", ""}}
	for _, r := range rs {
		cur := ""
		if r.Current {
			cur = "running"
		}
		rows = append(rows, []string{strconv.Itoa(r.Number), fmt.Sprintf("%.8s", r.Commit), r.CreatedAt.Local().Format("2006-01-02 15:04"), r.Reason, cur})
	}
	table(rows)
	return nil
}

func cmdScale(args []string) error {
	f := flags("scale")
	js := f.Bool("json", false, "print JSON")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return errors.New("usage: tcloud scale [app] <replicas>")
	}
	app, after, err := appArg(rest, 1)
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(after[0])
	if err != nil {
		return fmt.Errorf("%q is not a number", after[0])
	}
	c, err := connect()
	if err != nil {
		return err
	}
	var a api.App
	if err := c.call(http.MethodPost, "/v1/apps/"+app+"/scale", api.ScaleRequest{Replicas: n}, &a); err != nil {
		return err
	}
	if *js {
		return printJSON(a)
	}
	fmt.Printf("%s will have %s\n", app, plural(n, "replica"))
	return nil
}

// followDeploy prints progress and fails when the deploy fails.
func (c *client) followDeploy(d *api.Deploy, js bool) error {
	w := io.Writer(os.Stdout)
	if js {
		w = os.Stderr
	}
	if err := c.stream("/v1/deploys/"+d.ID+"/logs?follow=1", w); err != nil {
		return err
	}
	if err := c.call(http.MethodGet, "/v1/deploys/"+d.ID, nil, d); err != nil {
		return err
	}
	if js {
		if err := printJSON(d); err != nil {
			return err
		}
	}
	if d.Phase != store.Succeeded {
		return errSilent
	}
	return nil
}

func cmdRollback(args []string) error {
	f := flags("rollback")
	js := f.Bool("json", false, "print JSON")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	var q api.RollbackRequest
	if n := len(rest); n > 0 {
		if r, err := strconv.Atoi(rest[n-1]); err == nil {
			q.Release, rest = r, rest[:n-1]
		}
	}
	app, _, err := appArg(rest, 0)
	if err != nil {
		return err
	}
	c, err := connect()
	if err != nil {
		return err
	}
	var d api.Deploy
	if err := c.call(http.MethodPost, "/v1/apps/"+app+"/rollback", q, &d); err != nil {
		return err
	}
	return c.followDeploy(&d, *js)
}

func cmdSecrets(args []string) error {
	f := flags("secrets")
	app := f.String("app", "", "app name (default: from tcloud.yaml)")
	js := f.Bool("json", false, "print JSON")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	if *app == "" {
		if *app, err = localName(); err != nil {
			return fmt.Errorf("%w, or pass --app", err)
		}
	}
	if !build.ValidName(*app) {
		return fmt.Errorf("%q is not a valid app name", *app)
	}
	c, err := connect()
	if err != nil {
		return err
	}
	base := "/v1/apps/" + *app + "/secrets"
	if len(rest) == 0 || rest[0] == "list" {
		var names []string
		if err := c.call(http.MethodGet, base, nil, &names); err != nil {
			return err
		}
		if *js {
			return printJSON(names)
		}
		for _, n := range names {
			fmt.Println(n)
		}
		return nil
	}
	var d *api.Deploy
	switch verb, names := rest[0], rest[1:]; {
	case verb == "set" && len(names) == 1 && !strings.Contains(names[0], "="):
		// Arguments are visible to every user of the machine and stay in the
		// shell's history, so the value is read from standard input.
		if !secrets.ValidName(names[0]) {
			return fmt.Errorf("%q cannot be the name of an environment variable", names[0])
		}
		fmt.Fprintf(os.Stderr, "Value of %s (end with Enter, or pipe it in): ", names[0])
		b, err := io.ReadAll(io.LimitReader(lineOrPipe(), 64<<10))
		if err != nil {
			return err
		}
		v := strings.TrimRight(string(b), "\r\n")
		if v == "" {
			return errors.New("the value is empty")
		}
		if err := c.call(http.MethodPut, base, map[string]string{names[0]: v}, &d); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "\nStored "+names[0])
	case verb == "unset" && len(names) == 1 && secrets.ValidName(names[0]):
		if err := c.call(http.MethodDelete, base+"/"+names[0], nil, &d); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Removed "+names[0])
	default:
		return errors.New("usage: tcloud secrets [list | set NAME | unset NAME]; the value is read from standard input")
	}
	if d == nil {
		fmt.Fprintln(os.Stderr, "It will be used from the first deploy on.")
		return nil
	}
	return c.followDeploy(d, *js)
}

// lineOrPipe reads one line from a terminal, or everything from a pipe.
func lineOrPipe() io.Reader {
	st, err := os.Stdin.Stat()
	if err == nil && st.Mode()&os.ModeCharDevice != 0 {
		l, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		return strings.NewReader(l)
	}
	return os.Stdin
}

func cmdNodes(args []string) error {
	f := flags("nodes")
	js := f.Bool("json", false, "print JSON")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	c, err := connect()
	if err != nil {
		return err
	}
	switch {
	case len(rest) == 0:
		var ns []api.Node
		if err := c.call(http.MethodGet, "/v1/nodes", nil, &ns); err != nil {
			return err
		}
		if *js {
			return printJSON(ns)
		}
		rows := [][]string{{"NODE", "STATE", "CONTAINERS", "MEMORY ASSIGNED", "CPU ASSIGNED", "LAST SEEN"}}
		for _, n := range ns {
			st, seen := "online", "never"
			if !n.Online {
				st = "offline"
			}
			if !n.LastSeen.IsZero() {
				seen = time.Since(n.LastSeen).Round(time.Second).String() + " ago"
			}
			rows = append(rows, []string{n.Name, st, strconv.Itoa(n.Containers), fmt.Sprintf("%d/%dMB", n.MemoryUsed>>20, n.Memory>>20),
				fmt.Sprintf("%.2f/%g", n.CPUUsed, n.CPU), seen})
		}
		table(rows)
		return nil
	case len(rest) == 1 && rest[0] == "token":
		var t api.JoinToken
		if err := c.call(http.MethodPost, "/v1/nodes/token", nil, &t); err != nil {
			return err
		}
		if *js {
			return printJSON(t)
		}
		fmt.Println(t.Token)
		fmt.Fprintf(os.Stderr, "Valid once, until %s. Save it to a file on the new machine and run there:\n  tcloud agent --server %s --token-file <file>\n",
			t.Expires.Local().Format("15:04"), t.Server)
		return nil
	case len(rest) == 2 && rest[0] == "rm" && build.ValidName(rest[1]):
		if err := c.call(http.MethodDelete, "/v1/nodes/"+rest[1], nil, nil); err != nil {
			return err
		}
		fmt.Println("Removed " + rest[1])
		return nil
	}
	return errors.New("usage: tcloud nodes [token | rm <node>]")
}

func cmdBackup(args []string) error {
	rest, err := parse(flags("backup"), args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return errors.New("usage: tcloud backup <file>")
	}
	c, err := connect()
	if err != nil {
		return err
	}
	tmp := rest[0] + ".partial"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(c.stream("/v1/backup", f), f.Sync(), f.Close()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, rest[0]); err != nil {
		return err
	}
	fmt.Println("Saved " + rest[0] + ". Volumes and the master key are not included; without that key the secrets cannot be read.")
	return nil
}
