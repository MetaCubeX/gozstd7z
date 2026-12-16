// Command gozstd7z creates a new solid Zstandard 7z archive without invoking 7-Zip.
//
//	go build -o gozstd7z main.go
//	gozstd7z a archive.7z -m0=zstd -mx=22 -mhc=17 -r "*.mrs"
//	gozstd7z a filtered.7z '-ir!*.mrs' '-xr!geo-lite/*.mrs'
//
// -mx sets the data level (default 22). -mhc sets the independent header
// level (default 17). Use -mhc=off for a plain header or -mhc=on for level 17.
// -mmt controls both encoders, from 1 to GOMAXPROCS (the default).
// Use -mmt=4 for four workers, -mmtd2 for two fewer or -mmtp50 for half.
// Both -mmt=1 and -mmt=off select one worker.
// Use @file, -ir@file or -xr@file for UTF-8 lists, one relative pattern per line.
// Quote wildcards in shells that expand them before starting the command.
package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/metacubex/fastcompress/zstd"
)

const defaultHeaderLevel = 17
const usage = `Usage: gozstd7z a archive.7z [-m0=zstd] [-mx=1..22] [-mhc=on|off|1..22]
       [-mmt[=on|off|N]] [-r[-|0]] [-ssc[-]] [-spd]
       [pattern | @listfile | -i... | -x...] ...
  -mmt accepts 1 to GOMAXPROCS (default), or expressions like -mmtd2 and -mmtp50u1.
  -i and -x take [r[-|0]][w[-]] followed by !pattern or @listfile.
  -- stops switch and @listfile parsing.`

type options struct {
	output             string
	level, headerLevel int
	threads            int
	include, exclude   rules
	ignoreCase         bool
}

func parse(args []string) (options, error) {
	cpus := runtime.GOMAXPROCS(0)
	o := options{level: 22, headerLevel: defaultHeaderLevel, threads: cpus, ignoreCase: runtime.GOOS == "windows"}
	if len(args) < 3 || !strings.EqualFold(args[0], "a") {
		return o, errors.New(usage)
	}
	// Defer rule expansion so global switches apply regardless of their position.
	var selectors []string
	recurse, wildcard, switches := "r-", true, true
	for _, arg := range args[1:] {
		if !switches || !strings.HasPrefix(arg, "-") {
			switch {
			case o.output == "":
				o.output = arg
			case switches && strings.HasPrefix(arg, "@"):
				selectors = append(selectors, "-i"+arg)
			default:
				selectors = append(selectors, "-i!"+arg)
			}
			continue
		}
		switch s := strings.ToLower(arg); {
		case s == "--":
			switches = false
		case s == "-r" || s == "-r-" || s == "-r0":
			recurse = s[1:]
		case s == "-ssc" || s == "-ssc-":
			o.ignoreCase = s == "-ssc-"
		case s == "-spd":
			wildcard = false
		case strings.HasPrefix(s, "-i"), strings.HasPrefix(s, "-x"):
			selectors = append(selectors, arg)
		case s == "-m0=zstd":
		case strings.HasPrefix(s, "-mmt"):
			n, err := parseThreads(s, cpus)
			if err != nil {
				return o, err
			}
			o.threads = n
		case s == "-mhc=on":
			o.headerLevel = defaultHeaderLevel
		case s == "-mhc=off":
			o.headerLevel = 0
		case strings.HasPrefix(s, "-mx="), strings.HasPrefix(s, "-mhc="):
			key, value, _ := strings.Cut(s, "=")
			n, err := strconv.ParseUint(value, 10, 8)
			if err != nil || n < 1 || n > 22 {
				return o, fmt.Errorf("invalid Zstd level: %s (expected 1..22)", arg)
			}
			if key == "-mhc" {
				o.headerLevel = int(n)
			} else {
				o.level = int(n)
			}
		default:
			return o, fmt.Errorf("unsupported switch: %s", arg)
		}
	}
	if o.output == "" || len(selectors) == 0 {
		return o, errors.New(usage)
	}
	hasInclude := false
	for _, s := range selectors {
		set := &o.exclude
		if s[1] == 'i' || s[1] == 'I' {
			set = &o.include
			hasInclude = true
		}
		if err := set.expand(s, recurse, wildcard, o.ignoreCase); err != nil {
			return o, fmt.Errorf("%s: %w", s, err)
		}
	}
	// Exclusions alone select everything else. An empty include list selects nothing.
	if !hasInclude {
		err := o.include.add("*", "r-", true, false)
		return o, err
	}
	return o, nil
}

// 7-Zip ZS ParseMtProp evaluates terms left to right. Percentages always
// use the original CPU count, e.g. p50u1 means half the CPUs plus one.
func parseThreads(arg string, cpus int) (int, error) {
	// 7-Zip accepts a suffix on the property name or a separate value.
	s, value, _ := strings.Cut(arg[4:], "=")
	if s == "" {
		s = strings.TrimPrefix(value, "=")
	} else if value != "" {
		return 0, fmt.Errorf("invalid thread count: %s", arg)
	}
	switch s {
	case "on":
		return cpus, nil
	case "off":
		return 1, nil
	}
	n := int64(cpus)
	for s != "" {
		var sign int64
		switch s[0] {
		case 'd', '-':
			if s == "-" {
				return 1, nil
			}
			sign, s = -1, s[1:]
		case 'u', '+':
			if s == "+" {
				return cpus, nil
			}
			sign, s = 1, s[1:]
		}
		rest, percent := strings.CutPrefix(s, "p")
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		v := int64(1) // d and u without a number adjust by one.
		if i != 0 || sign == 0 {
			value, err := strconv.ParseUint(rest[:i], 10, 32)
			if err != nil {
				return 0, fmt.Errorf("invalid thread count: %s", arg)
			}
			v = int64(value)
		}
		if percent {
			v = int64(cpus) * v / 100
		}
		if sign == 0 {
			n = v
		} else {
			n += sign * v
		}
		s = rest[i:]
	}
	if n < 1 {
		return 1, nil
	}
	if n > int64(cpus) {
		return cpus, nil
	}
	return int(n), nil
}

type rules struct {
	byName   map[string][]pattern // Index literal basenames, even for large recursive lists.
	patterns []pattern
	nested   bool
}

type pattern struct {
	prefix             string
	parts              []string
	recursive, dirOnly bool
}

func (r *rules) expand(arg, recurse string, wildcard, fold bool) error {
	i := strings.IndexAny(arg, "!@")
	if i < 2 || i+1 == len(arg) {
		return errors.New("expected !pattern or @listfile")
	}
	mods := strings.ToLower(arg[2:i])
	var seenR, seenW bool
	for len(mods) > 0 {
		n := 1
		if len(mods) > 1 && (mods[1] == '-' || mods[1] == '0') {
			n++
		}
		switch m := mods[:n]; {
		case !seenR && (m == "r" || m == "r-" || m == "r0"):
			recurse, seenR = m, true
		case !seenW && (m == "w" || m == "w-"):
			wildcard, seenW = m == "w", true
		default:
			return fmt.Errorf("invalid filter modifier %q", m)
		}
		mods = mods[n:]
	}
	value := arg[i+1:]
	if arg[i] == '!' {
		return r.add(value, recurse, wildcard, fold)
	}
	data, err := os.ReadFile(value)
	if err != nil {
		return err
	}
	if !utf8.Valid(data) {
		return errors.New("list file must be UTF-8")
	}
	// List entries are paths relative to the working directory, never switches.
	for i, line := range strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if len(line) >= 2 && line[0] == '"' && line[len(line)-1] == '"' {
			line = line[1 : len(line)-1]
		}
		if line != "" {
			if err := r.add(line, recurse, wildcard, fold); err != nil {
				return fmt.Errorf("line %d: %w", i+1, err)
			}
		}
	}
	return nil
}

func (r *rules) add(raw, recurse string, wildcard, fold bool) error {
	name := filepath.ToSlash(filepath.Clean(raw))
	if raw == "" || filepath.IsAbs(raw) || !fs.ValidPath(name) || strings.IndexByte(name, 0) >= 0 {
		return fmt.Errorf("invalid relative pattern: %s", raw)
	}
	if fold {
		name = strings.ToUpper(name)
	}
	if name == "." {
		name, raw, wildcard = "*", "*", true
	}
	dirOnly := strings.HasSuffix(filepath.ToSlash(raw), "/")
	first := strings.IndexAny(name, "*?")
	rec := recurse == "r" || recurse == "r0" && first >= 0
	r.nested = r.nested || rec || strings.Contains(name, "/")
	p := pattern{recursive: rec, dirOnly: dirOnly}
	if !wildcard || first < 0 {
		if r.byName == nil {
			r.byName = make(map[string][]pattern)
		}
		prefix, base := path.Split(name)
		p.prefix = prefix
		r.byName[base] = append(r.byName[base], p)
		return nil
	}
	// A leading literal directory anchors the search. Recursion may skip
	// components only after that prefix, e.g. geo/*.mrs never matches x/geo/a.mrs.
	start := strings.LastIndexByte(name[:first], '/') + 1
	p.prefix = name[:start]
	p.parts = strings.Split(name[start:], "/")
	r.patterns = append(r.patterns, p)
	return nil
}

func (r *rules) matches(name string, dir bool) bool {
	if r.byName != nil {
		prefix, base := path.Split(name)
		for _, p := range r.byName[base] {
			if (dir || !p.dirOnly) && (prefix == p.prefix || p.recursive && strings.HasPrefix(prefix, p.prefix)) {
				return true
			}
		}
	}
	for _, p := range r.patterns {
		if (dir || !p.dirOnly) && p.matchPath(name) {
			return true
		}
	}
	return false
}

func (p pattern) matchPath(name string) bool {
	rest, ok := strings.CutPrefix(name, p.prefix)
	if !ok {
		return false
	}
	// Match the remaining components from the end. A star never crosses '/'.
	for i := len(p.parts) - 1; i >= 0; i-- {
		k := strings.LastIndexByte(rest, '/')
		if !wildcardMatch(p.parts[i], rest[k+1:]) {
			return false
		}
		if k < 0 {
			return i == 0
		}
		rest = rest[:k]
	}
	return p.recursive
}

// 7-Zip treats brackets literally. Retry only the latest star, one rune at a time.
func wildcardMatch(mask, name string) bool {
	var retry, tail string
	for len(name) > 0 {
		m, mn := utf8.DecodeRuneInString(mask)
		c, cn := utf8.DecodeRuneInString(name)
		switch {
		case m == '*':
			mask = mask[mn:]
			retry, tail = mask, name
		case m == '?' || mn != 0 && m == c:
			mask, name = mask[mn:], name[cn:]
		case tail != "":
			_, n := utf8.DecodeRuneInString(tail)
			tail = tail[n:]
			mask, name = retry, tail
		default:
			return false
		}
	}
	return strings.Trim(mask, "*") == ""
}

type entry struct {
	name      string
	size      int64
	mtime     uint64
	attr, crc uint32
}

// WalkDir already visits paths in component order. 7-Zip puts files with
// no stream first, preserving that order within each group.
func (o options) collect(root string) ([]entry, error) {
	var empty, files []entry
	// WalkDir is depth first. A selected directory includes its whole subtree,
	// even with -r-, but exclusions still apply to each descendant.
	var included string
	err := fs.WalkDir(os.DirFS(root), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." || !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}
		key := name
		if o.ignoreCase {
			key = strings.ToUpper(key)
		}
		if o.exclude.matches(key, d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if included != "" && !strings.HasPrefix(name, included) {
			included = ""
		}
		if included == "" {
			if !o.include.matches(key, d.IsDir()) {
				if d.IsDir() && !o.include.nested {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				included = name + "/"
			}
		}
		if d.IsDir() {
			return nil
		}
		if !utf8.ValidString(name) || strings.Contains(name, "\\") {
			return fmt.Errorf("invalid archive path %q", name)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		t := info.ModTime()
		// Windows FILETIME counts 100 ns ticks since 1601. Store the
		// POSIX regular-file mode above the 7-Zip Unix + archive flags.
		f := entry{name: name, size: info.Size(),
			mtime: uint64(t.Unix()+11644473600)*10000000 + uint64(t.Nanosecond()/100),
			attr:  (0100000|uint32(info.Mode().Perm()))<<16 | 0x8020}
		if f.size == 0 {
			empty = append(empty, f)
		} else {
			files = append(files, f)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(empty)+len(files) == 0 {
		return nil, errors.New("no matching files")
	}
	if len(empty) == 0 {
		return files, nil
	}
	return append(empty, files...), nil
}

func (o options) encoder(dst io.Writer, level int, size int64) (*zstd.Encoder, error) {
	// Like 7-Zip ZS, let Zstd tune the window and match tables without
	// writing the input size into the frame.
	return zstd.NewWriter(dst,
		zstd.WithEncoderZstdLevel(level),
		zstd.WithEncoderCRC(false),
		zstd.WithEncoderConcurrency(o.threads),
		zstd.WithConcurrentBlocks(true),
		zstd.WithEncoderSrcSizeHint(size),
	)
}

func (o options) writeFiles(dst io.Writer, root string, files []entry, total int64) (err error) {
	enc, err := o.encoder(dst, o.level, total)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, enc.Close()) }()
	sum := crc32.NewIEEE()
	for i, f := range files {
		in, err := os.Open(filepath.Join(root, filepath.FromSlash(f.name)))
		if err != nil {
			return err
		}
		sum.Reset()
		n, err := enc.ReadFrom(io.TeeReader(in, sum))
		err = errors.Join(err, in.Close())
		if err == nil && n != f.size {
			err = errors.New("file size changed during packing")
		}
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		files[i].crc = sum.Sum32()
	}
	return nil
}

func pack(out *os.File, root string, files []entry, o options) error {
	if _, err := out.Seek(32, io.SeekStart); err != nil {
		return err
	}
	empty := 0
	var total int64
	for _, f := range files {
		if f.size == 0 {
			empty++
		}
		total += f.size
	}
	if total != 0 {
		if err := o.writeFiles(out, root, files[empty:], total); err != nil {
			return err
		}
	}
	pos, err := out.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	packed := pos - 32
	next := fileHeader(files, empty, packed, total, o.level)
	if o.headerLevel != 0 {
		enc, err := o.encoder(out, o.headerLevel, int64(len(next)))
		if err != nil {
			return err
		}
		if _, err := enc.Write(next); err != nil {
			return err
		}
		if err := enc.Close(); err != nil {
			return err
		}
		end, err := out.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		next = encodedHeader(next, packed, end-pos, o.headerLevel)
		pos = end
	}
	if _, err := out.Write(next); err != nil {
		return err
	}
	_, err = out.WriteAt(startHeader(pos-32, next), 0)
	return err
}

func run(root string, o options) error {
	dest := o.output
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(root, dest)
	}
	files, err := o.collect(root)
	if err != nil {
		return err
	}
	// Reject an existing archive, even when two packers race to create it.
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return err
	}
	err = pack(out, root, files, o)
	if err = errors.Join(err, out.Close()); err != nil {
		os.Remove(dest)
		return err
	}
	fmt.Printf("%s: %d files\n", o.output, len(files))
	return nil
}

func main() {
	o, err := parse(os.Args[1:])
	if err == nil {
		err = run(".", o)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

var le = binary.LittleEndian

// Property IDs from the 7z format specification.
const (
	idEnd              = 0
	idMainStreamsInfo  = 4
	idFilesInfo        = 5
	idPackInfo         = 6
	idUnpackInfo       = 7
	idSubStreamsInfo   = 8
	idSize             = 9
	idCRC              = 0x0a
	idFolder           = 0x0b
	idCodersUnpackSize = 0x0c
	idNumUnpackStream  = 0x0d
	idEmptyStream      = 0x0e
	idEmptyFile        = 0x0f
	idName             = 0x11
	idMTime            = 0x14
	idWinAttributes    = 0x15
	idDummy            = 0x19
)

type header []byte

// A 7z UINT64 carries the count of following low bytes in the leading ones.
func (h *header) number(n uint64) {
	var low [8]byte
	le.PutUint64(low[:], n)
	for i := 0; i < 8; i++ {
		if n < 1<<(7*(i+1)) {
			*h = append(*h, byte(0xff<<(8-i))|byte(n>>(8*i)))
			*h = append(*h, low[:i]...)
			return
		}
	}
	*h = append(*h, 0xff)
	*h = append(*h, low[:]...)
}

// PackInfo and UnpackInfo for one Zstd folder. The caller finishes
// UnpackInfo with either the folder CRC (header) or just End (file data).
func (h *header) stream(offset, packed, size int64, level int) {
	*h = append(*h, idPackInfo)
	h.number(uint64(offset))
	*h = append(*h, 1, idSize)
	h.number(uint64(packed))
	*h = append(*h, idEnd, idUnpackInfo, idFolder, 1, 0, 1,
		0x24, 4, 0xf7, 0x11, 1, // Zstd method ID
		5, 1, 5, byte(level), 0, 0, // five coder properties (Zstd 1.5)
		idCodersUnpackSize)
	h.number(uint64(size))
}

// Like 7-Zip, align the values after the property prefix with a Dummy field.
func (h *header) property(id byte, size, align int, prefix ...byte) {
	p := header{id}
	p.number(uint64(size + len(prefix)))
	p = append(p, prefix...)
	padding := (-(len(*h) + len(p))) & (align - 1)
	if padding != 0 {
		if padding == 1 {
			padding += align
		}
		*h = append(*h, idDummy, byte(padding-2))
		*h = append(*h, make([]byte, padding-2)...)
	}
	*h = append(*h, p...)
}

func (h *header) bitmap(id byte, n, marked int) {
	h.property(id, (n+7)/8, 1)
	for i := 0; i < n; i += 8 {
		var v byte
		for j := 0; j < 8 && i+j < marked; j++ {
			v |= 0x80 >> j
		}
		*h = append(*h, v)
	}
}

func fileHeader(files []entry, empty int, packed, total int64, level int) header {
	h := header{1}
	streams := files[empty:]
	if len(streams) > 0 {
		h = append(h, idMainStreamsInfo)
		h.stream(0, packed, total, level)
		h = append(h, idEnd, idSubStreamsInfo)
		if len(streams) > 1 {
			h = append(h, idNumUnpackStream)
			h.number(uint64(len(streams)))
			h = append(h, idSize)
			for _, f := range streams[:len(streams)-1] {
				h.number(uint64(f.size))
			}
		}
		h = append(h, idCRC, 1)
		for _, f := range streams {
			h = le.AppendUint32(h, f.crc)
		}
		h = append(h, idEnd, idEnd)
	}
	h = append(h, idFilesInfo)
	h.number(uint64(len(files)))
	if empty != 0 {
		h.bitmap(idEmptyStream, len(files), empty)
		h.bitmap(idEmptyFile, empty, empty) // no directories
	}
	var names []byte
	for _, f := range files {
		for _, u := range utf16.Encode([]rune(f.name)) {
			names = le.AppendUint16(names, u)
		}
		names = append(names, 0, 0)
	}
	h.property(idName, len(names), 16, 0)
	h = append(h, names...)
	h.property(idMTime, 8*len(files), 8, 1, 0) // MTime, all defined, inline
	for _, f := range files {
		h = le.AppendUint64(h, f.mtime)
	}
	h.property(idWinAttributes, 4*len(files), 4, 1, 0)
	for _, f := range files {
		h = le.AppendUint32(h, f.attr)
	}
	return append(h, idEnd, idEnd)
}

func encodedHeader(raw header, offset, packed int64, level int) header {
	h := header{0x17}
	h.stream(offset, packed, int64(len(raw)), level)
	h = append(h, idCRC, 1)
	h = le.AppendUint32(h, crc32.ChecksumIEEE(raw))
	return append(h, idEnd, idEnd)
}

func startHeader(offset int64, next header) []byte {
	b := make([]byte, 32)
	copy(b, "7z\xbc\xaf\x27\x1c\x00\x04")
	le.PutUint64(b[12:], uint64(offset))
	le.PutUint64(b[20:], uint64(len(next)))
	le.PutUint32(b[28:], crc32.ChecksumIEEE(next))
	le.PutUint32(b[8:], crc32.ChecksumIEEE(b[12:]))
	return b
}
