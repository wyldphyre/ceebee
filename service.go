package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"ceebee/book"
	"ceebee/settings"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// BookInfo describes the open book to the frontend.
type BookInfo struct {
	BookID     string       `json:"bookId"`
	Title      string       `json:"title"`
	PageCount  int          `json:"pageCount"`
	CoverIndex int          `json:"coverIndex"`
	RTL        bool         `json:"rtl"`
	Spreads    [][]int      `json:"spreads"`   // two-page mode spreads
	Metadata   []book.Field `json:"metadata"`  // ComicInfo.xml fields, if any
	StartPage  int          `json:"startPage"` // page to open at: the saved position, or 0
	// OpenSeq orders opens, so the frontend can ignore a book that finished
	// opening after a newer one.
	OpenSeq uint64 `json:"openSeq"`
}

// ReaderService holds the open book and serves its pages.
type ReaderService struct {
	app      *application.App
	window   *application.WebviewWindow
	settings *settings.Store
	onOpen   func() // called after a book opens
	onClose  func() // called after the book is closed
	// called when Open Recent's or Resume's books change without a book
	// opening
	onListsChanged func()

	mu       sync.RWMutex
	book     *book.Book
	bookID   string
	bookPath string // absolute path, the key for its saved reading position
	bookSize int64  // file size, saved with its position
	bookSeq  uint64 // the openSeq of the open book

	// Counts opens as they start. An open that finishes after a newer one
	// has already been shown is thrown away, so a slow book can't replace
	// one opened after it.
	openSeq atomic.Uint64

	// A file the OS asked us to open before the frontend was ready for it.
	pendingPath   string
	frontendReady bool
}

// ChooseFile shows the native file dialog and returns the chosen book's path,
// or "" if the dialog is cancelled. The frontend opens it with OpenPath, so
// it can show that the book is loading.
func (s *ReaderService) ChooseFile() (string, error) {
	return s.app.Dialog.OpenFile().
		SetTitle("Open Comic").
		AddFilter("Comic Books", comicPatterns(runtime.GOOS)).
		PromptForSingleSelection()
}

// comicPatterns is the Open dialog's filter for comic archives. GTK matches
// patterns case-sensitively, so on Linux each letter is bracketed to also
// list files like "Book.CBZ". macOS and Windows already ignore case.
func comicPatterns(goos string) string {
	exts := []string{"cbz", "cbr", "cb7", "cbt"}
	patterns := make([]string, len(exts))
	for i, ext := range exts {
		if goos == "linux" {
			var b strings.Builder
			for _, r := range ext {
				if upper := unicode.ToUpper(r); upper != r {
					fmt.Fprintf(&b, "[%c%c]", r, upper)
				} else {
					b.WriteRune(r)
				}
			}
			ext = b.String()
		}
		patterns[i] = "*." + ext
	}
	return strings.Join(patterns, ";")
}

// OpenPath opens the book at path, replacing the current one. It returns nil
// if a book opened after it was shown first.
func (s *ReaderService) OpenPath(path string) (*BookInfo, error) {
	seq := s.openSeq.Add(1)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	b, err := book.Open(path, book.Options{
		DetectCovers:  s.settings.DetectCovers(),
		DetectCredits: s.settings.DetectCredits(),
		Progress:      s.progressReporter(seq),
	})
	if err != nil {
		// A book that has been moved or deleted is dropped from Open Recent.
		if errors.Is(err, fs.ErrNotExist) {
			s.forgetRecent(path)
		}
		return nil, err
	}
	var size int64
	if fi, err := os.Stat(path); err == nil {
		size = fi.Size()
	}
	if _, ok := s.settings.Position(path); !ok {
		s.adoptMovedPosition(path, size)
	}
	id := rand.Text()
	start := 0
	if pos, ok := s.settings.Position(path); ok {
		// Find the page by name, in case the pages' order has changed since,
		// such as by turning on cover detection.
		start = pos.Page
		if i := b.PageIndex(pos.Name); pos.Name != "" && i >= 0 {
			start = i
		}
	}
	if start < 0 || start >= b.PageCount() {
		start = 0
	}

	s.mu.Lock()
	if seq < s.bookSeq {
		s.mu.Unlock()
		b.Close()
		return nil, nil
	}
	old := s.book
	s.book, s.bookID, s.bookPath, s.bookSize, s.bookSeq = b, id, path, size, seq
	s.mu.Unlock()
	if old != nil {
		old.Close()
	}

	// A book read as its pages are shown is measured once showing, so its
	// spreads only know about the covers until then.
	alone := b.Alone
	if alone == nil {
		alone = b.CoverFlags()
		go s.measurePages(b, id)
	}
	info := &BookInfo{
		BookID:     id,
		Title:      b.Title,
		PageCount:  b.PageCount(),
		CoverIndex: b.CoverIndex,
		RTL:        b.RTL,
		Spreads:    book.BuildSpreads(b.PageCount(), b.CoverIndex, alone),
		Metadata:   b.Metadata,
		StartPage:  start,
		OpenSeq:    seq,
	}
	if err := s.settings.AddRecent(path); err != nil {
		log.Printf("saving recent files: %v", err)
	}
	if s.onOpen != nil {
		s.onOpen()
	}
	return info, nil
}

// SpreadsChanged gives a book's two-page spreads once its pages have been
// measured, finding the wide ones, which are shown on their own.
type SpreadsChanged struct {
	BookID  string  `json:"bookId"`
	Spreads [][]int `json:"spreads"`
}

// measurePages measures the pages of a book read as its pages are shown,
// once its first page has been read so as not to slow that down, and sends
// its spreads to the frontend if it is still open.
func (s *ReaderService) measurePages(b *book.Book, id string) {
	select {
	case <-b.FirstPageRead():
	case <-time.After(2 * time.Second):
	}
	alone := b.MeasurePages()
	s.mu.RLock()
	current := s.bookID == id
	s.mu.RUnlock()
	if current && s.app != nil {
		s.app.Event.Emit("spreads-changed", SpreadsChanged{
			BookID:  id,
			Spreads: book.BuildSpreads(b.PageCount(), b.CoverIndex, alone),
		})
	}
}

// progressReporter returns a book.Options.Progress function that sends the
// percentage loaded to the frontend, only when it changes, and only while
// the open numbered seq is the latest to have started.
func (s *ReaderService) progressReporter(seq uint64) func(done, total int64) {
	if s.app == nil {
		return nil
	}
	last := -1
	return func(done, total int64) {
		if total <= 0 || s.openSeq.Load() != seq {
			return
		}
		if percent := int(done * 100 / total); percent != last {
			last = percent
			s.app.Event.Emit("open-progress", percent)
		}
	}
}

// adoptMovedPosition gives a book the saved position it had before it was
// renamed or moved to path, if there is one, and drops its old path from
// Open Recent.
func (s *ReaderService) adoptMovedPosition(path string, size int64) {
	exists := func(p string) bool {
		_, err := os.Stat(p)
		return !errors.Is(err, fs.ErrNotExist)
	}
	old, ok := s.settings.FindMoved(path, size, exists)
	if !ok {
		return
	}
	if err := s.settings.MovePosition(old, path); err != nil {
		log.Printf("saving reading position: %v", err)
	}
	if err := s.settings.RemoveRecent(old); err != nil {
		log.Printf("saving recent files: %v", err)
	}
}

// closeBook closes the open book, if there is one, and tells the frontend to
// go back to the opening screen. An open still under way is thrown away.
func (s *ReaderService) closeBook() {
	s.mu.Lock()
	old := s.book
	s.book, s.bookID, s.bookPath, s.bookSize = nil, "", "", 0
	// Opens that started before now finish with a lower number than this,
	// so are discarded; the next open gets this number and is shown.
	s.bookSeq = s.openSeq.Load() + 1
	s.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if s.onClose != nil {
		s.onClose()
	}
	if s.app != nil {
		s.app.Event.Emit("book-closed")
	}
}

func (s *ReaderService) forgetRecent(path string) {
	if !slices.Contains(s.settings.Recent(), path) {
		return
	}
	if err := s.settings.RemoveRecent(path); err != nil {
		log.Printf("saving recent files: %v", err)
	}
	s.listsChanged()
}

func (s *ReaderService) listsChanged() {
	if s.onListsChanged != nil {
		s.onListsChanged()
	}
}

// Reopen opens the current book again after a setting that changes its page
// order, starting at the page that was at index page.
func (s *ReaderService) Reopen(page int) (*BookInfo, error) {
	s.mu.RLock()
	path, name := s.bookPath, ""
	if s.book != nil {
		name = s.book.PageName(page)
	}
	s.mu.RUnlock()
	if path == "" {
		return nil, nil
	}
	info, err := s.OpenPath(path)
	if info == nil || err != nil {
		return nil, err
	}
	// Another open, or closing the window, may have replaced the book since.
	s.mu.RLock()
	if s.book != nil && s.bookID == info.BookID {
		if i := s.book.PageIndex(name); i >= 0 {
			info.StartPage = i
		}
	}
	s.mu.RUnlock()
	return info, nil
}

// currentPath returns the open book's path, or "" if none is open.
func (s *ReaderService) currentPath() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bookPath
}

// ViewSettings returns the saved toolbar settings.
func (s *ReaderService) ViewSettings() settings.View {
	return s.settings.View()
}

// SaveViewSettings saves the toolbar settings.
func (s *ReaderService) SaveViewSettings(v settings.View) {
	if err := s.settings.SetView(v); err != nil {
		log.Printf("saving settings: %v", err)
	}
}

// SavePosition records the page reached in the open book, if bookID is still
// the open book.
func (s *ReaderService) SavePosition(bookID string, page int) {
	s.mu.RLock()
	path, current := s.bookPath, bookID == s.bookID
	pos := settings.Position{Page: page, Size: s.bookSize}
	if current {
		pos.PageCount, pos.Title = s.book.PageCount(), s.book.Title
		// Page 0 is saved without a name: it means the start of the book,
		// which stays page 0 whatever the order.
		if page > 0 {
			pos.Name = s.book.PageName(page)
		}
	}
	s.mu.RUnlock()
	if !current {
		return
	}
	if err := s.settings.SetPosition(path, pos); err != nil {
		log.Printf("saving reading position: %v", err)
	}
}

// UnfinishedBook is a book left part-way through, for the opening screen.
type UnfinishedBook struct {
	Path      string    `json:"path"`
	Title     string    `json:"title"`
	Page      int       `json:"page"`      // index of the page reached
	PageCount int       `json:"pageCount"` // 0 if not known
	Time      time.Time `json:"time"`      // when it was last read
}

// maxResume is how many unfinished books File › Resume and the opening
// screen list.
const maxResume = 10

// UnfinishedBooks returns the books left part-way through, most recently
// read first, leaving out the open book.
func (s *ReaderService) UnfinishedBooks() []UnfinishedBook {
	current := s.currentPath()
	books := []UnfinishedBook{}
	for _, b := range s.settings.Unfinished() {
		if b.Path == current {
			continue
		}
		if len(books) == maxResume {
			break
		}
		books = append(books, UnfinishedBook{
			Path:      b.Path,
			Title:     unfinishedTitle(b),
			Page:      b.Page,
			PageCount: b.PageCount,
			Time:      b.Time,
		})
	}
	return books
}

// unfinishedTitle is the book's title, or for positions saved before titles
// were, its file name without the extension.
func unfinishedTitle(b settings.Unfinished) string {
	if b.Title != "" {
		return b.Title
	}
	return book.FileTitle(b.Path)
}

// ForgetPosition drops the saved position in a book, removing it from the
// lists of unfinished books.
func (s *ReaderService) ForgetPosition(path string) {
	if err := s.settings.ForgetPosition(path); err != nil {
		log.Printf("saving settings: %v", err)
	}
	s.listsChanged()
}

// ScreenArea is the usable area of the screen the window is on, without the
// menu bar, Dock or taskbar, in the units Wails reports screens in.
type ScreenArea struct {
	ScreenWidth int `json:"screenWidth"` // the whole screen's width
	X           int `json:"x"`
	Y           int `json:"y"`
	Width       int `json:"width"`
	Height      int `json:"height"`
}

// WindowScreen returns the usable area of the screen the window is on. The
// runtime's Screens.GetCurrent can't be used for this: it looks up the
// focused window, and crashes the app when there is none, such as while a
// file is dragged in from Finder.
func (s *ReaderService) WindowScreen() (*ScreenArea, error) {
	if s.window == nil {
		return nil, errors.New("no window")
	}
	screen, err := s.window.GetScreen()
	if err != nil {
		return nil, err
	}
	if screen == nil {
		return nil, errors.New("the window isn't on a screen")
	}
	work := screen.WorkArea
	return &ScreenArea{
		ScreenWidth: screen.Bounds.Width,
		X:           work.X,
		Y:           work.Y,
		Width:       work.Width,
		Height:      work.Height,
	}, nil
}

// ResizeWindow sets the window's size. The runtime's Window.SetSize can't be
// used for this: on Linux it has no effect once the window is showing.
func (s *ReaderService) ResizeWindow(width, height int) {
	if s.window != nil {
		resizeWindow(s.window, width, height)
	}
}

// Version returns the app version.
func (s *ReaderService) Version() string {
	return version
}

// StartupPath returns the file to open when the frontend starts: one the OS
// asked to open while it was loading, or else one passed on the command line.
func (s *ReaderService) StartupPath() string {
	s.mu.Lock()
	s.frontendReady = true
	path := s.pendingPath
	s.pendingPath = ""
	s.mu.Unlock()
	if path != "" {
		return path
	}
	return fileArg(os.Args, "")
}

// fileArg returns the first file named in a command line, after the program
// name, made absolute against dir if one is given, or "".
func fileArg(args []string, dir string) string {
	for _, arg := range args[min(1, len(args)):] {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if dir != "" && !filepath.IsAbs(arg) {
			arg = filepath.Join(dir, arg)
		}
		return arg
	}
	return ""
}

// openFromOS opens a file the OS asked us to open, such as one double-clicked
// in Finder. Before the frontend has started, it is held for StartupPath.
func (s *ReaderService) openFromOS(path string) {
	s.mu.Lock()
	ready := s.frontendReady
	if !ready {
		s.pendingPath = path
	}
	s.mu.Unlock()
	if ready {
		s.app.Event.Emit("open-file", path)
	}
}

// pageMiddleware serves /book/{bookID}/page/{index} from the open book.
func (s *ReaderService) pageMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, "/book/")
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		id, indexStr, ok := strings.Cut(rest, "/page/")
		index, err := strconv.Atoi(indexStr)
		if !ok || err != nil {
			http.NotFound(w, r)
			return
		}

		// Reading can be slow, or stall on a network share, so it's done
		// without the lock, which opening another book needs. A book closed
		// meanwhile fails the read, and the frontend no longer wants it.
		s.mu.RLock()
		b := s.book
		current := b != nil && id == s.bookID
		s.mu.RUnlock()
		if !current {
			http.NotFound(w, r)
			return
		}
		data, ctype, err := b.Page(index)
		if err != nil {
			if os.IsNotExist(err) {
				http.NotFound(w, r)
			} else {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		w.Header().Set("Content-Type", ctype)
		w.Write(data)
	})
}
