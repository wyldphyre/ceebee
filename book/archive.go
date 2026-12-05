// Package book opens comic book archives and exposes their pages.
package book

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/bodgit/sevenzip"
	"github.com/nwaples/rardecode/v2"
)

// Format is an archive container format.
type Format int

const (
	FormatUnknown Format = iota
	FormatZip
	FormatRar
	Format7z
	FormatTar
)

// ErrUnsupported is returned when a file is not a readable comic archive.
var ErrUnsupported = errors.New("unsupported or unreadable file")

// ErrNoPages is returned when an archive contains no images.
var ErrNoPages = errors.New("archive contains no images")

// maxBookBytes limits how much a CBR, CB7 or CBT book's pages can add up to,
// since they are read into memory, so a huge or damaged archive can't use it
// all up. A variable so tests can lower it.
var maxBookBytes int64 = 2 << 30

// ErrTooLarge is returned when a book read into memory is over maxBookBytes.
var ErrTooLarge = errors.New("book is too large to open: its pages add up to more than 2 GB")

// maxPageBytes limits how big one page can be, and maxComicInfoBytes how big
// ComicInfo.xml can be, when read from a book read as its pages are shown. A
// crafted archive's entry can expand to many gigabytes. Variables so tests
// can lower them.
var (
	maxPageBytes      int64 = 256 << 20
	maxComicInfoBytes int64 = 1 << 20
)

// ErrPageTooLarge is returned for a page over maxPageBytes.
var ErrPageTooLarge = errors.New("page is too large to show")

var imageTypes = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".webp": "image/webp",
	".avif": "image/avif",
	".bmp":  "image/bmp",
}

// Book is an open comic archive.
type Book struct {
	Title      string
	CoverIndex int
	RTL        bool
	// Alone marks the pages shown on their own in two-page mode, besides the
	// cover: wide pages, and the covers found by Options.DetectCovers. It is
	// nil for a book read as its pages are shown, until MeasurePages is
	// called.
	Alone    []bool
	Metadata []Field // ComicInfo.xml fields; nil if there is none

	pages  []string // entry names, sorted
	covers []string // the pages moved to the front by Options.DetectCovers

	// CBZ and non-solid CBR: pages are read as they're shown, through a
	// cache that reads ahead.
	zr       *zip.ReadCloser
	zipFiles map[string]*zip.File
	rarFiles map[string]*rardecode.File
	cache    *pageCache

	// Solid CBR, CB7, CBT: page bytes are read into memory when the book
	// opens.
	data map[string][]byte
}

// DetectFormat identifies the archive format from its magic bytes, falling
// back to the file extension.
func DetectFormat(header []byte, name string) Format {
	switch {
	case bytes.HasPrefix(header, []byte("PK\x03\x04")), bytes.HasPrefix(header, []byte("PK\x05\x06")):
		return FormatZip
	case bytes.HasPrefix(header, []byte("Rar!\x1a\x07")):
		return FormatRar
	case bytes.HasPrefix(header, []byte("7z\xbc\xaf\x27\x1c")):
		return Format7z
	case len(header) >= 262 && string(header[257:262]) == "ustar":
		return FormatTar
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".cbz":
		return FormatZip
	case ".cbr":
		return FormatRar
	case ".cb7":
		return Format7z
	case ".cbt":
		return FormatTar
	}
	return FormatUnknown
}

// Options change the order of a book's pages.
type Options struct {
	// DetectCovers moves pages whose file names contain the word "cover" or
	// "covers" to the front, each shown on its own, when ComicInfo.xml doesn't
	// say which page is the cover.
	DetectCovers bool
	// DetectCredits moves pages whose file names contain the word "credit" or
	// "credits" to the end.
	DetectCredits bool
	// Progress, if set, is called as the book opens with how many bytes of
	// the file have been read and the file's size, for books read into
	// memory: solid CBR, CB7 and CBT. CBZ and other CBR books open without
	// reading their pages.
	Progress func(done, total int64)
}

// Open opens the comic archive at filename.
func Open(filename string, opts Options) (*Book, error) {
	header, err := readHeader(filename)
	if err != nil {
		// Both are wrapped, so callers can tell a missing file with
		// errors.Is(err, fs.ErrNotExist).
		return nil, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}

	var p *progress
	if opts.Progress != nil {
		if fi, err := os.Stat(filename); err == nil {
			p = &progress{total: fi.Size(), report: opts.Progress}
		}
	}

	b := &Book{}
	var names []string
	switch DetectFormat(header, filename) {
	case FormatZip:
		names, err = b.openZip(filename)
	case FormatRar:
		names, err = b.openRar(filename)
		if errors.Is(err, errSolid) {
			names, err = b.readAll(filename, p, walkRar)
		}
	case Format7z:
		names, err = b.readAll(filename, p, walk7z)
	case FormatTar:
		names, err = b.readAll(filename, p, walkTar)
	default:
		return nil, ErrUnsupported
	}
	if err != nil {
		b.Close()
		if errors.Is(err, ErrTooLarge) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}

	b.pages = PageNames(names)
	if len(b.pages) == 0 {
		b.Close()
		return nil, ErrNoPages
	}

	var info *ComicInfo
	if name := findComicInfo(names); name != "" {
		if data, err := b.read(name, maxComicInfoBytes); err == nil {
			info, _ = ParseComicInfo(data)
			b.Metadata, _ = ParseMetadata(data)
		}
	}
	b.Title = info.TitleOr(FileTitle(filename))
	b.RTL = info.IsRTL()

	// ComicInfo.xml numbers pages in their natural order, so note the cover
	// it names before any pages move.
	coverIndex, namedCover := info.FrontCover(len(b.pages))
	coverName := b.pages[coverIndex]
	var covers []string
	if opts.DetectCovers && !namedCover {
		b.pages, covers = movePages(b.pages, "cover", true)
	}
	if opts.DetectCredits {
		b.pages, _ = movePages(b.pages, "credit", false)
	}
	if namedCover {
		b.CoverIndex = b.PageIndex(coverName)
	}

	b.covers = covers
	if b.cache == nil {
		// The pages are in memory, so measuring them is quick.
		b.Alone = b.MeasurePages()
	}
	return b, nil
}

// MeasurePages returns which pages are shown on their own in two-page mode,
// besides the cover: wide pages, and the covers found by
// Options.DetectCovers. Open does this for books read into memory. For books
// read as their pages are shown, each page's header must be read from the
// file, which can take a while, so Alone is left nil and the caller can call
// this once the book is showing, using CoverFlags until then. It is safe to
// call while pages are being read.
func (b *Book) MeasurePages() []bool {
	alone := WideFlags(b.pageSizes())
	for _, name := range b.covers {
		alone[b.PageIndex(name)] = true
	}
	return alone
}

// CoverFlags is Alone as far as it is known without measuring the pages: the
// covers found by Options.DetectCovers.
func (b *Book) CoverFlags() []bool {
	alone := make([]bool, len(b.pages))
	for _, name := range b.covers {
		alone[b.PageIndex(name)] = true
	}
	return alone
}

// FirstPageRead is closed once a page of a book read as its pages are shown
// has been read, so that measuring its pages can wait until then, rather
// than slow that page down. It is nil for books read into memory.
func (b *Book) FirstPageRead() <-chan struct{} {
	if b.cache == nil {
		return nil
	}
	return b.cache.firstRead
}

// sizeWorkers is how many pages are measured at once. Measuring a CBZ page
// reads its header from the file, which mostly waits on the disk or network,
// so measuring several at once is much faster over a network.
const sizeWorkers = 8

// pageSizes reads every page's dimensions, several at once.
func (b *Book) pageSizes() []image.Point {
	sizes := make([]image.Point, len(b.pages))
	total := int64(len(b.pages))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(sizeWorkers, len(b.pages)) {
		wg.Go(func() {
			for {
				i := next.Add(1) - 1
				// A book closed while being measured, such as by opening
				// another, isn't wanted, so stop reading it.
				if i >= total || b.cache != nil && b.cache.isClosed() {
					return
				}
				sizes[i] = b.pageSize(b.pages[i])
			}
		})
	}
	wg.Wait()
	return sizes
}

// FileTitle is a book's title when it has none of its own: its file name
// without the extension.
func FileTitle(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// movePages moves the pages whose file names contain word, or its plural, as
// a word of their own, to the front or the end, keeping their order. It
// returns the new order and the pages it moved.
func movePages(pages []string, word string, toFront bool) (ordered, moved []string) {
	var rest []string
	for _, name := range pages {
		if hasWord(name, word) {
			moved = append(moved, name)
		} else {
			rest = append(rest, name)
		}
	}
	if toFront {
		return append(moved, rest...), moved
	}
	return append(rest, moved...), moved
}

// hasWord reports whether a file name, without its folders or extension,
// contains word or word+"s", ignoring case. Words are runs of letters, so
// "cover" is found in "Batman_01_Cover2.jpg" but not in "Discovery 01.jpg".
func hasWord(name, word string) bool {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	base = strings.TrimSuffix(base, path.Ext(base))
	words := strings.FieldsFunc(strings.ToLower(base), func(r rune) bool { return !unicode.IsLetter(r) })
	return slices.Contains(words, word) || slices.Contains(words, word+"s")
}

func readHeader(filename string) ([]byte, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	header := make([]byte, 512)
	n, err := io.ReadFull(f, header)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return header[:n], nil
}

func (b *Book) openZip(filename string) ([]string, error) {
	zr, err := zip.OpenReader(filename)
	if err != nil {
		return nil, err
	}
	// Go's deflate reader reads the archive 4 KB at a time, so a 2 MB page
	// takes hundreds of reads, each a round trip over a network.
	zr.RegisterDecompressor(zip.Deflate, func(r io.Reader) io.ReadCloser {
		return flate.NewReader(bufio.NewReaderSize(r, pageBufferSize))
	})
	b.zr = zr
	b.zipFiles = make(map[string]*zip.File)
	b.cache = newPageCache()
	var names []string
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		b.zipFiles[f.Name] = f
		names = append(names, f.Name)
	}
	return names, nil
}

// errSolid is returned by openRar for a solid archive, whose files can only
// be read in order, so it is read into memory instead.
var errSolid = errors.New("solid archive")

// openRar lists a RAR archive's files, to be read as they're shown.
// Listing only reads the file headers, which is quick even for a large
// archive.
func (b *Book) openRar(filename string) ([]string, error) {
	files, err := rardecode.List(filename, rardecode.BufferSize(pageBufferSize))
	if err != nil {
		return nil, err
	}
	b.rarFiles = make(map[string]*rardecode.File)
	var names []string
	for _, f := range files {
		if f.Solid {
			return nil, errSolid
		}
		if f.IsDir {
			continue
		}
		b.rarFiles[f.Name] = f
		names = append(names, f.Name)
	}
	b.cache = newPageCache()
	return names, nil
}

// readBufferSize is how much of a CBR or CBT file read into memory is read
// at a time.
const readBufferSize = 1 << 20

// pageBufferSize is how much of a page is read at a time from a book read as
// its pages are shown. Pages are read one at a time, and only their headers
// when measuring, so this is smaller than readBufferSize: big enough that
// most page headers take one read.
const pageBufferSize = 64 << 10

// walkFunc calls visit for every regular file in an archive, in archive order.
// It reports how far through the file it has read to p, which may be nil.
type walkFunc func(filename string, p *progress, visit func(name string, r io.Reader) error) error

// readAll reads every page and ComicInfo.xml into memory, up to
// maxBookBytes in all.
func (b *Book) readAll(filename string, p *progress, walk walkFunc) ([]string, error) {
	b.data = make(map[string][]byte)
	var names []string
	var total int64
	err := walk(filename, p, func(name string, r io.Reader) error {
		names = append(names, name)
		if !isPage(name) && !isComicInfo(name) {
			return nil
		}
		// Read at most one byte past the limit, to tell if it's over.
		data, err := io.ReadAll(io.LimitReader(r, maxBookBytes-total+1))
		if err != nil {
			return err
		}
		if total += int64(len(data)); total > maxBookBytes {
			return ErrTooLarge
		}
		b.data[name] = data
		return nil
	})
	return names, err
}

func walkRar(filename string, p *progress, visit func(string, io.Reader) error) error {
	// Comic archives are many megabytes, so read them in large pieces, which
	// matters over a network.
	opts := []rardecode.Option{rardecode.BufferSize(readBufferSize)}
	if p != nil {
		opts = append(opts, rardecode.FileSystem(trackedFS{p}))
	}
	r, err := rardecode.OpenReader(filename, opts...)
	if err != nil {
		return err
	}
	defer r.Close()
	for {
		h, err := r.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.IsDir {
			continue
		}
		if err := visit(h.Name, r); err != nil {
			return err
		}
	}
}

func walk7z(filename string, p *progress, visit func(string, io.Reader) error) error {
	var r *sevenzip.Reader
	// OpenReader joins the volumes of a multi-volume archive (.7z.001).
	if p == nil || strings.HasSuffix(filename, ".001") {
		rc, err := sevenzip.OpenReader(filename)
		if err != nil {
			return err
		}
		defer rc.Close()
		r = &rc.Reader
	} else {
		f, err := openTracked(filename, p)
		if err != nil {
			return err
		}
		defer f.Close()
		if r, err = sevenzip.NewReader(f, p.total); err != nil {
			return err
		}
	}
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = visit(f.Name, rc)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func walkTar(filename string, p *progress, visit func(string, io.Reader) error) error {
	f, err := openTracked(filename, p)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(bufio.NewReaderSize(f, readBufferSize))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if err := visit(h.Name, tr); err != nil {
			return err
		}
	}
}

func (b *Book) open(name string) (io.ReadCloser, error) {
	if b.zr != nil {
		f, ok := b.zipFiles[name]
		if !ok {
			return nil, os.ErrNotExist
		}
		return f.Open()
	}
	if b.rarFiles != nil {
		f, ok := b.rarFiles[name]
		if !ok {
			return nil, os.ErrNotExist
		}
		return f.Open()
	}
	data, ok := b.data[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// read reads an entry, failing with ErrPageTooLarge if it is over limit bytes.
func (b *Book) read(name string, limit int64) ([]byte, error) {
	rc, err := b.open(name)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	// Read at most one byte past the limit, to tell if it's over.
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, ErrPageTooLarge
	}
	return data, err
}

// PageCount returns the number of pages.
func (b *Book) PageCount() int { return len(b.pages) }

// PageName returns the archive entry name of the page at index, or "".
func (b *Book) PageName(index int) string {
	if index < 0 || index >= len(b.pages) {
		return ""
	}
	return b.pages[index]
}

// PageIndex returns the index of the page with the given entry name, or -1.
func (b *Book) PageIndex(name string) int {
	return slices.Index(b.pages, name)
}

// Page returns the bytes and content type of the page at index.
func (b *Book) Page(index int) ([]byte, string, error) {
	if index < 0 || index >= len(b.pages) {
		return nil, "", os.ErrNotExist
	}
	name := b.pages[index]
	var data []byte
	var err error
	if b.cache != nil {
		data, err = b.readPage(index)
	} else {
		data, err = b.read(name, maxPageBytes)
	}
	if err != nil {
		return nil, "", err
	}
	return data, imageTypes[strings.ToLower(path.Ext(name))], nil
}

// Close releases the archive.
func (b *Book) Close() error {
	if b.cache != nil {
		b.cache.close()
	}
	if b.zr != nil {
		return b.zr.Close()
	}
	return nil
}

// PageNames filters archive entry names down to page images and sorts them
// naturally by full path.
func PageNames(names []string) []string {
	var pages []string
	for _, name := range names {
		if isPage(name) {
			pages = append(pages, name)
		}
	}
	sort.SliceStable(pages, func(i, j int) bool { return NaturalLess(pages[i], pages[j]) })
	return pages
}

func isPage(name string) bool {
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.HasSuffix(name, "/") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "__MACOSX" {
			return false
		}
	}
	base := path.Base(name)
	if strings.HasPrefix(base, ".") {
		return false
	}
	_, ok := imageTypes[strings.ToLower(path.Ext(base))]
	return ok
}

func isComicInfo(name string) bool {
	return strings.EqualFold(path.Base(strings.ReplaceAll(name, "\\", "/")), "ComicInfo.xml")
}

// findComicInfo returns the ComicInfo.xml entry, preferring the archive root.
func findComicInfo(names []string) string {
	found := ""
	for _, name := range names {
		if !isComicInfo(name) {
			continue
		}
		if !strings.ContainsAny(name, "/\\") {
			return name
		}
		if found == "" {
			found = name
		}
	}
	return found
}

// NaturalLess compares strings case-insensitively, treating runs of digits as
// numbers, so "page2" sorts before "page10".
func NaturalLess(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	for a != "" && b != "" {
		if isDigit(a[0]) && isDigit(b[0]) {
			na, ra := splitDigits(a)
			nb, rb := splitDigits(b)
			ta, tb := strings.TrimLeft(na, "0"), strings.TrimLeft(nb, "0")
			if len(ta) != len(tb) {
				return len(ta) < len(tb)
			}
			if ta != tb {
				return ta < tb
			}
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			a, b = ra, rb
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func splitDigits(s string) (digits, rest string) {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	return s[:i], s[i:]
}
