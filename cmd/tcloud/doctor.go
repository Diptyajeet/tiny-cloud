package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
)

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// cmdDoctor only looks. The port check binds a port for an instant.
func cmdDoctor(args []string) error {
	f := flags("doctor")
	js := f.Bool("json", false, "print JSON")
	if _, err := parse(f, args); err != nil {
		return err
	}
	var out []check
	add := func(name string, ok bool, detail, fix string) {
		if ok {
			fix = ""
		}
		out = append(out, check{name, ok, detail, fix})
	}
	p, err := exec.LookPath("git")
	add("git", err == nil, p, "install git")
	if c, err := connect(); err == nil {
		err := c.call(http.MethodGet, "/v1/apps", nil, nil)
		add("control plane", err == nil, c.URL, fmt.Sprint(err))
	}
	if runtime.GOOS == "linux" {
		systemChecks(add)
		for _, a := range []string{"127.0.0.1:7070", "127.0.0.1:7071", "127.0.0.1:7072", "127.0.0.1:8080", "127.0.0.1:8443"} {
			l, err := net.Listen("tcp", a)
			if err == nil {
				l.Close()
			}
			add("port "+a, err == nil, "free", "in use; fine if tcloud is already running, otherwise choose another port")
		}
	}
	bad := 0
	for _, c := range out {
		if !c.OK {
			bad++
		}
	}
	if *js {
		if err := printJSON(out); err != nil {
			return err
		}
	} else {
		for _, c := range out {
			if c.OK {
				fmt.Printf("ok    %s: %s\n", c.Name, c.Detail)
			} else {
				fmt.Printf("FAIL  %s: %s\n", c.Name, c.Fix)
			}
		}
		if runtime.GOOS != "linux" {
			fmt.Printf("This is %s: the CLI works here, but the server's machines have to run Linux.\n", runtime.GOOS)
		}
	}
	if bad > 0 {
		if !*js {
			fmt.Fprintf(os.Stderr, "%s failed\n", plural(bad, "check"))
		}
		return errSilent
	}
	return nil
}
