package main

import (
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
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
		cfg.PrintHelpAndExit()
	}

	if cfg.Verbose {
		logger = newLogger(charmlog.DebugLevel)
		server_command += " --verbose"
	}
	slog.SetDefault(logger)
	syscall.Umask(0)

	ig, err := files.NewMatcher(cfg.Ignore)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	if cfg.Dryrun {
		logger.Info("performing dry run...")
	}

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
		fmt.Fprintf(os.Stderr, "expected <source> <destination>, got %d arguments\n", len(args))
		return 1
	}

	from := args[0]
	to := args[1]

	if strings.Contains(from, ":") && strings.Contains(to, ":") {
		logger.Error("both source and target cannot be remote")
		return 1
	}

	push := true
	var local, remotePath, remote string
	var pipe func(string, string) exec.Pipe
	if !strings.Contains(from, ":") && !strings.Contains(to, ":") {
		pipe = osexec.NewPipe
		local = from
		remote, remotePath = to, to
	} else {
		pipe = ssh.NewPipe
		if strings.Contains(from, ":") {
			remote = from
			local = to
			push = false
		} else {
			remote = to
			local = from
		}
		remote, remotePath = ssh.ParseDestination(remote)
	}

	if local == "" || remotePath == "" {
		fmt.Fprintln(os.Stderr, "empty source or destination path")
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
	err = transfer(local, remotePath, localIndex, push, st)
	ws.Close()
	ws.Wait()
	st.Clear()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if n := ws.Failures(); n > 0 {
		fmt.Fprintf(os.Stderr, "%d operations failed\n", n)
		return 1
	}
	return 0
}

func transfer(local, remotePath string, localIndex <-chan client.Side, push bool, st *client.Status) error {
	c, err := client.NewClient(local, remotePath, localIndex, ws, cfg.Ignore, st)
	if err != nil {
		return fmt.Errorf("failed to create client: %w", err)
	}
	if push {
		err = c.Push()
	} else {
		err = c.Pull()
	}
	if err != nil {
		return fmt.Errorf("file transfer failed: %w", err)
	}
	return nil
}
