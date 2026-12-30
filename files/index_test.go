package files

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

func dir(p string) Entry  { return Entry{p, MetaData{Mode: os.ModeDir | 0755}} }
func file(p string) Entry { return Entry{p, MetaData{Size: 1, Mode: 0644, Time: 1}} }
func link(p, to string) Entry {
	return Entry{p, MetaData{Mode: os.ModeSymlink | 0777, Link: to}}
}

func TestIndexRoundTrip(t *testing.T) {
	in := FileIndex{
		{".", MetaData{Mode: os.ModeDir | os.ModeSticky | 0755, Time: 1700000000}},
		{"a.txt", MetaData{Size: 12, Mode: 0644, Time: 1700000005}},
		{"a.txt.bak", MetaData{Mode: os.ModeSetuid | 0755, Time: 1600000000}},
		{"dir", MetaData{Mode: os.ModeDir | 0500, Time: 1700000001}},
		{"dir/link", MetaData{Mode: os.ModeSymlink | 0777, Time: 1700000002, Link: "../a.txt"}},
		{"dir/ünï.go", MetaData{Size: 1 << 40, Mode: os.ModeSetgid | 0600, Time: 1800000000}},
	}
	b, err := msgpack.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out FileIndex
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip mismatch:\n in: %v\nout: %v", in, out)
	}
}

func TestNilIndexRoundTrip(t *testing.T) {
	type reply struct{ Index FileIndex }
	b, err := msgpack.Marshal(&reply{})
	if err != nil {
		t.Fatal(err)
	}
	var out reply
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Index) != 0 {
		t.Fatalf("expected empty index, got %v", out.Index)
	}
}

func TestIndexRejectsBadPrefix(t *testing.T) {
	b, _ := msgpack.Marshal([]any{5, "x", 0644, 0, 1})
	var out FileIndex
	if err := msgpack.Unmarshal(b, &out); err == nil {
		t.Fatal("expected error for prefix longer than previous path")
	}
}

func TestMakeIndexTreeOrder(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"a/x", "b"} {
		os.MkdirAll(filepath.Join(root, d), 0755)
	}
	for _, f := range []string{"-z", "a-b", "a.c", "a/x/y", "a/!", "b/c"} {
		os.WriteFile(filepath.Join(root, f), nil, 0644)
	}
	os.Symlink("a", filepath.Join(root, "l"))

	idx, err := MakeIndex(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range idx {
		got = append(got, e.Path)
	}
	want := []string{".", "-z", "a", "a/!", "a/x", "a/x/y", "a-b", "a.c", "b", "b/c", "l"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if err := idx.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	for name, idx := range map[string]FileIndex{
		"root not first": {file("a"), dir(".")},
		"out of order":   {dir("."), file("b"), file("a")},
		"duplicate":      {dir("."), file("a"), file("a")},
		"unsafe":         {dir("."), file("../x")},
		"absolute":       {dir("."), file("/etc/passwd")},
		"under symlink":  {dir("."), link("l", "/etc"), file("l/passwd")},
	} {
		if idx.Validate() == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	ok := FileIndex{dir("."), link("l", "x"), file("l-x"), dir("m"), file("m/l")}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCompare(t *testing.T) {
	newer := file("same")
	newer.Meta.Time = 2
	src := FileIndex{dir("."), file("a"), dir("d"), file("d/x"), file("f2d"), link("l", "new"), file("new"), newer}
	dst := FileIndex{dir("."), file("a"), dir("d"), file("d/x"), dir("f2d"), file("f2d/y"), link("l", "old"), dir("old"), dir("old/s"), file("old/s/z"), file("same")}

	d := Compare(src, dst, CompareOpts{})
	var changed []string
	for _, c := range d.Changed {
		changed = append(changed, c.Path)
	}
	if want := []string{"f2d", "l", "new", "same"}; !reflect.DeepEqual(changed, want) {
		t.Errorf("changed %v, want %v", changed, want)
	}
	if want := []string{"f2d"}; !reflect.DeepEqual(d.Replaced, want) {
		t.Errorf("replaced %v, want %v", d.Replaced, want)
	}
	if want := []string{"old"}; !reflect.DeepEqual(d.Removed, want) {
		t.Errorf("removed %v, want %v", d.Removed, want)
	}
	if d.Deleted != 5 {
		t.Errorf("deleted %d, want 5", d.Deleted)
	}
	if d.Changed[0].Old == nil || !d.Changed[0].Old.IsDir() || d.Changed[2].Old != nil {
		t.Errorf("unexpected Old metadata: %+v", d.Changed)
	}
}

func TestCompareOpts(t *testing.T) {
	edited, stale := file("edited"), file("stale")
	edited.Meta.Time, stale.Meta.Time = 2, 0
	src := FileIndex{dir("."), file("edited"), file("f2d"), file("stale")}
	dst := FileIndex{dir("."), edited, file("extra"), dir("f2d"), file("f2d/y"), stale}

	d := Compare(src, dst, CompareOpts{Update: true, NoDelete: true})
	var changed []string
	for _, c := range d.Changed {
		changed = append(changed, c.Path)
	}
	if want := []string{"f2d", "stale"}; !reflect.DeepEqual(changed, want) {
		t.Errorf("changed %v, want %v", changed, want)
	}
	if want := []string{"f2d"}; !reflect.DeepEqual(d.Replaced, want) {
		t.Errorf("replaced %v, want %v", d.Replaced, want)
	}
	if d.Removed != nil || d.Deleted != 2 {
		t.Errorf("removed %v, deleted %d, want none and 2", d.Removed, d.Deleted)
	}
}

func TestSub(t *testing.T) {
	idx := FileIndex{dir("."), dir("bin"), file("bin/x"), file("binary"), dir("other"), file("other/x")}
	want := FileIndex{{".", idx[1].Meta}, {"x", idx[2].Meta}}
	if got := idx.Sub("bin"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
