package main

import (
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"syscall"
	"time"

	charmlog "github.com/charmbracelet/log"

	"github.com/mattemagikern/lace/cfg"
	"github.com/mattemagikern/lace/client"
	"github.com/mattemagikern/lace/exec"
	"github.com/mattemagikern/lace/exec/osexec"
	"github.com/mattemagikern/lace/exec/ssh"
	"github.com/mattemagikern/lace/files"
	"github.com/mattemagikern/lace/protocol"
	"github.com/mattemagikern/lace/server"
)

func newLogger(level charmlog.Level) *slog.Logger {
	return slog.New(charmlog.NewWithOptions(os.Stderr, charmlog.Options{
		Level:           level,
		ReportTimestamp: true,
		TimeFormat:      time.Kitchen,
	}))
}

var (
	logger         = newLogger(charmlog.ErrorLevel)
	server_command = "lace --server"

	numCPU    = runtime.NumCPU() * 2
	cacheSize = numCPU * 5
	ws        = client.MakeWorkSet(uint(cacheSize))
)

func main() {
	os.Exit(run())
}

func run() int {
	start := time.Now()
	args, err := cfg.Make()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	if cfg.Version {
		fmt.Println(cfg.VersionString(), "protocol", protocol.Version)
		return 0
	}

	if cfg.Help {
		cfg.Usage(os.Stdout)
		return 0
	}

	if cfg.Verbose {
		logger = newLogger(charmlog.DebugLevel)
		server_command += " --verbose"
	}
	slog.SetDefault(logger)
	syscall.Umask(0)

	if cfg.Server {
		logger.Info("starting server instance...")
		w := server.NewServer(exec.NewStdPipe())
		if err := w.Server(); err != nil {
			logger.Error(fmt.Sprintf("%v", err))
			return 1
		}
		logger.Info("server instance exiting...")
		return 0
	}

	if len(args) != 2 {
		fmt.Fprintf(os.Stderr, "expected <source> <destination>, got %d arguments\n\n", len(args))
		cfg.Usage(os.Stderr)
		return 1
	}

	from, to := args[0], args[1]
	push := true
	local, remote, remotePath := from, to, to
	pipe := osexec.NewPipe
	switch {
	case ssh.IsRemote(from) && ssh.IsRemote(to):
		fmt.Fprintln(os.Stderr, "both source and destination cannot be remote")
		return 1
	case ssh.IsRemote(from):
		push, local = false, to
		remote, remotePath = ssh.ParseDestination(from)
		pipe = ssh.NewPipe
	case ssh.IsRemote(to):
		remote, remotePath = ssh.ParseDestination(to)
		pipe = ssh.NewPipe
	}

	if local == "" || remotePath == "" {
		fmt.Fprintln(os.Stderr, "empty source or destination path")
		return 1
	}

	ignore, err := files.LoadIgnore(local, cfg.Ignore)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ig, err := files.NewMatcher(ignore)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	localIndex := client.StartIndex(local, ig)
	st := client.NewStatus(os.Stderr)
	defer st.Clear()

	st.Set("Connecting...")
	if err := ws.SpawnWorkers(cfg.Jobs, remote, server_command, pipe); err != nil {
		st.Clear()
		fmt.Fprintf(os.Stderr, "failed to connect: %v\n", err)
		return 1
	}
	summary, err := transfer(local, remotePath, localIndex, push, ignore, st)
	ws.Close()
	ws.Wait()
	st.Clear()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if cfg.Dryrun {
		summary = "dry run: " + summary
	}
	fmt.Printf("%s in %s\n", summary, time.Since(start).Round(time.Millisecond))
	if n := ws.Failures(); n > 0 {
		fmt.Fprintf(os.Stderr, "%d operations failed\n", n)
		return 1
	}
	return 0
}

func transfer(local, remotePath string, localIndex <-chan client.Side, push bool, ignore []string, st *client.Status) (string, error) {
	c, err := client.NewClient(local, remotePath, localIndex, ws, ignore, st)
	if err != nil {
		return "", fmt.Errorf("failed to create client: %w", err)
	}
	if push {
		err = c.Push()
	} else {
		err = c.Pull()
	}
	if err != nil {
		return "", fmt.Errorf("file transfer failed: %w", err)
	}
	return c.Summary, nil
}
