package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/brunoborges/ghx/src/internal/governor"
)

func runGate(args []string) {
	flags := flag.NewFlagSet("gate", flag.ExitOnError)
	dir := flags.String("dir", "", "private state directory")
	addr := flags.String("addr", "127.0.0.1:18771", "loopback listener")
	check := flags.Bool("check", false, "validate the policy file and exit: status 1 on any unknown field")
	flags.Parse(args)
	g, err := governor.New(*dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *check {
		// The install step runs this before the daemon ever starts: a field
		// the gate does not know is inert configuration, and the operator who
		// wrote it believes in a protection that does not exist.
		if len(g.PolicyUnknown) > 0 {
			for _, f := range g.PolicyUnknown {
				fmt.Fprintf(os.Stderr, "unknown policy field: %s\n", f)
			}
			os.Exit(1)
		}
		fmt.Println("policy check: clean")
		return
	}
	if len(g.PolicyUnknown) > 0 {
		fmt.Fprintf(os.Stderr, "POLICY UNKNOWN FIELDS (inert configuration, service continues): %v\n", g.PolicyUnknown)
	}
	// Gate policy and credential material are installed locally by devmsg.
	g.Invalidate = func() {
		path := filepath.Join(*dir, "epoch")
		tmp := path + ".tmp"
		if os.WriteFile(tmp, []byte(fmt.Sprint(time.Now().UnixNano())), 0644) == nil {
			os.Rename(tmp, path)
		}
	}
	ln, err := g.Start(*addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer ln.Close()
	json.NewEncoder(os.Stdout).Encode(map[string]any{"gate": "ready", "floor": g.Policy.Floor, "status_ttl": g.Policy.StatusTTL})
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(ch)
	<-ch
}
