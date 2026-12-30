package cfg

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Mattemagikern/flags"
)

var (
	TIME     string = ""
	VERSION  string = ""
	Version         = false
	Verbose         = false
	Server          = false
	Help            = false
	Dryrun          = false
	Update          = false
	NoDelete        = false
	Jobs            = runtime.NumCPU()
	Ignore   []string

	f = flags.NewFlagSet()
)

func Make() ([]string, error) {
	f.SetFlag(&Version, flags.Key{"", "--version"}, "Prints version")
	f.SetFlag(&Verbose, flags.Key{"-v", "--verbose"}, "enables verbose logging")
	f.SetFlag(&Help, flags.Key{"-h", "--help"}, "Prints this message")
	f.SetFlag(&Dryrun, flags.Key{"-n", "--dry-run"}, "list what would change, transfer nothing")
	f.SetFlag(&Dryrun, flags.Key{"", "--dryrun"}, "same as --dry-run")
	f.SetFlag(&Update, flags.Key{"-u", "--update"}, "skip files that are newer on the destination")
	f.SetFlag(&NoDelete, flags.Key{"", "--no-delete"}, "keep destination files that are missing from the source")
	f.SetFlag(&Server, flags.Key{"", "--server"}, "starts server instance")
	f.SetFlag(&Jobs, flags.Key{"-j", "--jobs"}, "number of concurrent file transfers (default numcpu)")
	f.SetFlag(&Ignore, flags.Key{"-i", "--ignore"}, "skip paths matching pattern (repeatable)")

	args, err := f.Parse(os.Args[1:])
	if err != nil {
		return nil, fmt.Errorf("failed to parse flags: %v", err)
	}
	if Jobs < 1 {
		return nil, fmt.Errorf("--jobs must be at least 1, got %d", Jobs)
	}
	return args, nil
}

func Usage(w io.Writer) {
	fmt.Fprintf(w, "Usage: %s [options] <source> <destination>\n\n", filepath.Base(os.Args[0]))
	fmt.Fprintln(w, "One side may be remote: [user@]host[:port]:path\n\nOptions:")
	for _, line := range f.Help() {
		fmt.Fprintf(w, "  %-18s %s\n", line[0], line[1])
	}
}

func VersionString() string {
	if TIME == "" {
		return VERSION
	}
	return VERSION + " @ " + TIME
}
