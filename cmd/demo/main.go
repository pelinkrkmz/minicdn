// Command demo runs a whole MiniCDN cluster on this machine and lets you stop
// and start its parts to see how the rest reacts. Run it from the repository.
package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const dir = ".minicdn-demo" // binaries and logs

type part struct {
	name string
	args []string
	cmd  *exec.Cmd
}

func edge(n string) []string {
	return []string{"edge", "-name", "edge" + n, "-addr", "127.0.0.1:808" + n,
		"-redis", "127.0.0.1:16379", "-behind-lb"}
}

func main() {
	parts := []*part{
		{name: "redis", args: []string{"devredis"}},
		{name: "origin", args: []string{"origin"}},
		{name: "edge1", args: edge("1")},
		{name: "edge2", args: edge("2")},
		{name: "edge3", args: edge("3")},
		{name: "lb", args: []string{"lb"}},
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
	for _, p := range parts {
		if err := p.start(); err != nil {
			fmt.Fprintln(os.Stderr, p.name+":", err)
		}
	}
	fmt.Printf(`
MiniCDN is running at http://127.0.0.1:8000 (logs in %s)
Commands: stop NAME | start NAME | quit
Names:    redis origin edge1 edge2 edge3 lb
`, dir)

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
	bin, err := filepath.Abs(filepath.Join(dir, p.args[0]))
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	log, err := os.OpenFile(filepath.Join(dir, p.name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer log.Close() // the child keeps its own handle
	cmd := exec.Command(bin, p.args[1:]...)
	cmd.Stdout, cmd.Stderr = log, log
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
