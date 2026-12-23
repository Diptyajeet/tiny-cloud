package build

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type mapSource map[string]string

func (m mapSource) Files() (out []string, _ error) {
	for k := range m {
		out = append(out, k)
	}
	return
}
func (m mapSource) Read(n string) ([]byte, error) {
	if s, ok := m[n]; ok {
		return []byte(s), nil
	}
	return nil, fmt.Errorf("no %s", n)
}

func TestDetect(t *testing.T) {
	for name, c := range map[string]struct {
		src  mapSource
		kind string
		run  string
		err  string
	}{
		"go":        {src: mapSource{"go.mod": ""}, kind: "Go", run: "/app/.tcloud/app"},
		"node":      {src: mapSource{"package.json": `{"scripts":{"start":"x"}}`}, kind: "Node.js", run: "npm start"},
		"node main": {src: mapSource{"package.json": `{"main":"m.js"}`}, kind: "Node.js", run: "node m.js"},
		"python":    {src: mapSource{"requirements.txt": "", "app.py": ""}, kind: "Python", run: "python app.py"},
		"static":    {src: mapSource{"index.html": ""}, kind: "static site", run: "httpd -f -p 3000 -h /app"},
		"custom":    {src: mapSource{"tcloud.yaml": "run: ./x"}, kind: "custom", run: "./x"},
		"override":  {src: mapSource{"go.mod": "", "tcloud.yaml": "run: a && b"}, kind: "Go", run: "/bin/sh -c a && b"},
		"unknown":   {src: mapSource{"README": ""}, err: "could not detect"},
		"no start":  {src: mapSource{"package.json": "{}"}, err: "could not tell how to start"},
		"typo":      {src: mapSource{"index.html": "", "tcloud.yaml": "replcas: 2"}, err: "replcas"},
	} {
		cfg, p, err := Detect(c.src, "demo")
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: error %v, want %q", name, err, c.err)
			}
			continue
		}
		if err != nil || p.Kind != c.kind || strings.Join(p.Run, " ") != c.run || cfg.Name != "demo" {
			t.Errorf("%s: %+v %+v %v", name, cfg, p, err)
		}
	}
}

func TestConfigExampleFromBrief(t *testing.T) {
	c, err := ParseConfig([]byte("name: my-app\nbuild: npm ci\nrun: npm start\nport: 3000\nreplicas: 2\nmemory: 256MB\ncpu: 0.5\nhealth: /health\n"))
	if err != nil || c.Complete() != nil {
		t.Fatal(err)
	}
	want := Config{Name: "my-app", Build: "npm ci", Run: "npm start", Port: 3000, Replicas: 2, Memory: 256 << 20, CPU: .5, Health: "/health"}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("%+v", c)
	}
	b, _ := c.Marshal()
	if again, err := ParseConfig(b); err != nil || !reflect.DeepEqual(again, want) {
		t.Errorf("round trip: %+v %v", again, err)
	}
}

func TestConfigRejects(t *testing.T) {
	for _, s := range []string{
		"name: ../x", "name: A", "port: 70000", "memory: 1", "memory: 1MB", "memory: -5GB", "cpu: .nan", "cpu: 0.001",
		"health: http://evil", "health: \"/a b\"", "replicas: -1", "replicas: 1000",
		"replicas: 2\nvolumes: [{name: d, path: /data}]", "volumes: [{name: d, path: /proc/x}]",
		"volumes: [{name: d, path: /a/../etc}]", "volumes: [{name: ../d, path: /data}]", "volumes: [{name: d, path: /}]",
		"autoscale: {min: 3, max: 1, cpu: 50}", "autoscale: {min: 1, max: 2}", "a: 1", "---\n---\n",
	} {
		c, err := ParseConfig([]byte(s))
		if err == nil {
			if c.Name == "" {
				c.Name = "app"
			}
			err = c.Complete()
		}
		if err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestCommand(t *testing.T) {
	for in, want := range map[string][]string{
		"npm start":  {"npm", "start"},
		"A=1 x":      {"/bin/sh", "-c", "A=1 x"},
		"x $(id)":    {"/bin/sh", "-c", "x $(id)"},
		"  x   y  ":  {"x", "y"},
		"x --a=b":    {"x", "--a=b"},
		"echo 'a b'": {"/bin/sh", "-c", "echo 'a b'"},
	} {
		if got := Command(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func FuzzParseConfig(f *testing.F) {
	f.Add([]byte("name: my-app\nmemory: 256MB\ncpu: 0.5\nvolumes:\n  - name: data\n    path: /data\n"))
	f.Add([]byte("a: &a [*a]"))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := ParseConfig(b)
		if err != nil || c.Complete() != nil {
			return
		}
		if !ValidName(c.Name) || c.Memory < 16<<20 || c.Port < 1 {
			t.Fatalf("invalid config accepted: %+v", c)
		}
		for _, v := range c.Volumes {
			if strings.Contains(v.Path, "..") && strings.Contains(v.Path, "/../") || strings.Contains(v.Name, "/") {
				t.Fatalf("unsafe volume accepted: %+v", v)
			}
		}
	})
}
