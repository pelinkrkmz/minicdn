// Command demo runs a whole MiniCDN cluster on this machine and lets you stop
// and start its parts to see how the rest reacts. Run it from the repository.
//
// With -monitor it also runs Prometheus and Grafana, which must have been
// unpacked into .tools/prometheus and .tools/grafana.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	dir   = ".minicdn-demo" // binaries, logs and monitoring data
	tools = ".tools"
)

type part struct {
	name   string
	args   []string // args[0] is a program built from ./cmd, or a path
	env    []string // in addition to our own environment
	manual bool     // started only on request
	cmd    *exec.Cmd
}

func edge(n string) []string {
	return []string{"edge", "-name", "edge" + n, "-addr", "127.0.0.1:808" + n,
		"-redis", "127.0.0.1:16379", "-behind-lb",
		"-metrics", "127.0.0.1:910" + n}
}

// monitoring returns the parts for -monitor.
func monitoring() ([]*part, error) {
	abs := func(elem ...string) string {
		p, err := filepath.Abs(filepath.Join(elem...))
		if err != nil {
			fatal(err)
		}
		return p
	}
	prometheus := abs(tools, "prometheus", "prometheus"+exe())
	grafana := abs(tools, "grafana", "bin", "grafana"+exe())
	for _, p := range []string{prometheus, grafana} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("-monitor: %w (see README.md)", err)
		}
	}
	return []*part{
		{name: "prometheus", args: []string{prometheus,
			"--config.file=" + abs("deploy", "prometheus.yml"),
			"--storage.tsdb.path=" + abs(dir, "prometheus"),
			"--storage.tsdb.retention.time=1d",
			"--web.listen-address=127.0.0.1:9090"}},
		{name: "grafana", args: []string{grafana, "server", "--homepath", abs(tools, "grafana")},
			env: []string{
				"GF_SERVER_HTTP_ADDR=127.0.0.1", // no password below, so stay local
				"GF_SERVER_HTTP_PORT=3000",
				"GF_AUTH_ANONYMOUS_ENABLED=true",
				"GF_PATHS_DATA=" + abs(dir, "grafana"),
				"GF_PATHS_LOGS=" + abs(dir, "grafana"),
				"GF_PATHS_PROVISIONING=" + abs("deploy", "grafana", "provisioning"),
				"MINICDN_DASHBOARDS=" + abs("deploy", "grafana", "dashboards"),
				"GF_DASHBOARDS_DEFAULT_HOME_DASHBOARD_PATH=" + abs("deploy", "grafana", "dashboards", "minicdn.json"),
				"GF_DASHBOARDS_MIN_REFRESH_INTERVAL=2s",
				"GF_ANALYTICS_REPORTING_ENABLED=false",
				"GF_ANALYTICS_CHECK_FOR_UPDATES=false",
				"GF_ANALYTICS_CHECK_FOR_PLUGIN_UPDATES=false",
				"GF_PLUGINS_PREINSTALL_DISABLED=true",
			}},
	}, nil
}

func exe() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func main() {
	monitor := flag.Bool("monitor", false, "also run Prometheus and Grafana")
	flag.Parse()
	parts := []*part{
		{name: "redis", args: []string{"devredis"}},
		{name: "origin", args: []string{"origin"}},
		{name: "edge1", args: edge("1")},
		{name: "edge2", args: edge("2")},
		{name: "edge3", args: edge("3")},
		{name: "lb", args: []string{"lb", "-metrics", "127.0.0.1:9100"}},
		{name: "traffic", args: []string{"traffic"}, manual: true},
	}
	if *monitor {
		extra, err := monitoring()
		if err != nil {
			fatal(err)
		}
		parts = append(parts, extra...)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fatal(err)
	}
	fmt.Println("building...")
	build := exec.Command("go", "build", "-o", dir+string(filepath.Separator), "./cmd/...")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		fatal(err)
	}
	names := make([]string, len(parts))
	for i, p := range parts {
		names[i] = p.name
		if p.manual {
			continue
		}
		if err := p.start(); err != nil {
			fmt.Fprintln(os.Stderr, p.name+":", err)
		}
	}
	fmt.Printf(`
MiniCDN is running at http://127.0.0.1:8000 (logs in %s)
Commands: stop NAME | start NAME | quit
Names:    %s
"start traffic" sends a steady stream of visitors.
`, dir, strings.Join(names, " "))
	if *monitor {
		fmt.Println("Dashboard: http://127.0.0.1:3000 (takes a moment to start)")
	}

	in := bufio.NewScanner(os.Stdin)
	for fmt.Print("> "); in.Scan(); fmt.Print("> ") {
		words := strings.Fields(in.Text())
		if len(words) == 0 {
			continue
		}
		if words[0] == "quit" {
			break
		}
		i := -1
		if len(words) == 2 {
			i = slices.IndexFunc(parts, func(p *part) bool { return p.name == words[1] })
		}
		switch {
		case i >= 0 && words[0] == "stop":
			parts[i].stop()
			fmt.Println(words[1], "stopped")
		case i >= 0 && words[0] == "start":
			if err := parts[i].start(); err != nil {
				fmt.Println(err)
			} else {
				fmt.Println(words[1], "started")
			}
		default:
			fmt.Println("try: stop edge1, start edge1, stop origin, quit")
		}
	}
	for _, p := range parts {
		p.stop()
	}
}

func (p *part) start() error {
	if p.cmd != nil {
		return fmt.Errorf("%s is already running", p.name)
	}
	bin := p.args[0]
	if !filepath.IsAbs(bin) {
		var err error
		if bin, err = filepath.Abs(filepath.Join(dir, bin+exe())); err != nil {
			return err
		}
	}
	log, err := os.OpenFile(filepath.Join(dir, p.name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer log.Close() // the child keeps its own handle
	cmd := exec.Command(bin, p.args[1:]...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Env = append(os.Environ(), p.env...)
	if err := cmd.Start(); err != nil {
		return err
	}
	p.cmd = cmd
	return nil
}

// stop kills the process, like a crash would.
func (p *part) stop() {
	if p.cmd != nil {
		p.cmd.Process.Kill()
		p.cmd.Wait()
		p.cmd = nil
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "demo:", err)
	os.Exit(1)
}
