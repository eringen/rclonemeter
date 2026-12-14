package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

const version = "0.2.0"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Print(err)
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "export" {
		flags := flag.NewFlagSet("rclonemeter export", flag.ContinueOnError)
		sock := flags.String("socket", "", "Private rclone UNIX socket")
		output := flags.String("output", "", "Destination for aggregate counters")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return fmt.Errorf("unexpected exporter argument")
		}
		return exportLoop(ctx, *sock, *output)
	}
	flags := flag.NewFlagSet("rclonemeter", flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: rclonemeter [options] | export --socket PATH --output PATH")
		flags.PrintDefaults()
	}
	configPath := flags.String("config", "config.json", "JSON configuration")
	check := flags.Bool("check", false, "Validate the configuration and read each source once")
	showVersion := flags.Bool("version", false, "Print version")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument")
	}
	if *showVersion {
		fmt.Println("rclonemeter", version)
		return nil
	}
	c, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	var clients []collector
	for _, s := range c.Sources {
		client := newCollector(s)
		clients = append(clients, client)
		defer client.client.CloseIdleConnections()
	}
	if *check {
		values := collect(ctx, clients)
		for _, s := range c.Sources {
			state := "unavailable"
			if _, ok := values[s.ID]; ok {
				state = "ok"
			}
			fmt.Println(s.ID, state)
		}
		if len(values) != len(c.Sources) {
			return fmt.Errorf("some sources unavailable")
		}
		return nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return err
	}
	defer ln.Close()
	m, err := newMonitor(c)
	if err != nil {
		return err
	}
	defer m.store.db.Close()
	sample := func() error {
		readings := collect(ctx, clients)
		if ctx.Err() != nil {
			return nil
		}
		return m.record(time.Now(), readings)
	}
	if err = sample(); err != nil || ctx.Err() != nil {
		return err
	}
	server := http.Server{Handler: m.routes(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(ln) }()
	defer func() {
		shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		server.Shutdown(shutdown)
	}()
	log.Printf("rclonemeter %s listening on %s", version, ln.Addr())
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-stopped:
			return err
		case <-tick.C:
			if err := sample(); err != nil {
				return fmt.Errorf("save history: %w", err)
			}
		}
	}
}
