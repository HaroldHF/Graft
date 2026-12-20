package ast

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/odvcencio/gotreesitter"
)

var errParserPanic = errors.New("ast parser panic")

// Compile-time check that Indexer satisfies ASTIndexer.
var _ ASTIndexer = (*Indexer)(nil)

// Indexer implements ASTIndexer using pure-Go gotreesitter grammars behind
// pre-parse size/binary/symlink guardrails and a bounded worker pool.
type Indexer struct {
	cfg     Config
	ignored ignoredDirMatcher

	// onBeforeParse is an optional internal test hook invoked immediately before
	// parser.ParseStrict so unit tests can verify zero parser invocations on
	// pre-parse skipped files (e.g., 2 MiB minified bundles or binary files).
	onBeforeParse func(relPath string)
}

// NewIndexer validates cfg and constructs a pure-Go AST Indexer.
func NewIndexer(cfg Config) (*Indexer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	// Defensive copy of caller's slice.
	ignoredCopy := make([]string, len(cfg.IgnoredDirs))
	copy(ignoredCopy, cfg.IgnoredDirs)
	cfg.IgnoredDirs = ignoredCopy

	return &Indexer{
		cfg:     cfg,
		ignored: newIgnoredDirMatcher(cfg.IgnoredDirs),
	}, nil
}

// IndexRepo walks rootDir, filters ignored directories, symlinks/junctions,
// oversized files, and binary files pre-parse, parses supported files using a
// bounded worker pool, and returns a deterministically sorted RepoIndex.
func (idx *Indexer) IndexRepo(ctx context.Context, rootDir string) (*RepoIndex, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	realRoot, err := resolveRealRoot(rootDir)
	if err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, fmt.Errorf("open repository root: %w", err)
	}
	defer func() {
		_ = root.Close()
	}()

	candidates, stats, err := collectCandidates(ctx, realRoot, idx.cfg, idx.ignored)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(candidates) == 0 {
		return &RepoIndex{
			Files: []FileSymbols{},
			Stats: stats,
		}, nil
	}

	workerCount := idx.cfg.MaxWorkers
	if workerCount > len(candidates) {
		workerCount = len(candidates)
	}

	type workerParser struct {
		lang   *gotreesitter.Language
		parser *gotreesitter.Parser
	}

	type parseOutcome struct {
		file            FileSymbols
		indexed         bool
		skippedTooLarge bool
		skippedBinary   bool
		skippedSymlink  bool
		timedOut        bool
		memoryBudgetHit bool
		parseErr        bool
		oversizedPath   string
		fatalErr        error
	}
	type parseJob struct {
		out  *parseOutcome
		file candidateFile
		done *sync.WaitGroup
	}

	jobs := make(chan parseJob)

	var wgWorkers sync.WaitGroup
	wgWorkers.Add(workerCount)
	for w := 0; w < workerCount; w++ {
		go func() {
			defer wgWorkers.Done()
			// One parser instance per language per worker goroutine (never shared),
			// loading grammars lazily only for languages encountered in the repo.
			parsers := make(map[Language]workerParser, len(languageSpecs))

			runJob := func(job parseJob) {
				defer job.done.Done()

				if err := ctx.Err(); err != nil {
					*job.out = parseOutcome{fatalErr: err}
					return
				}

				src, readErr := readSourceBounded(root, job.file.relPath, idx.cfg.MaxFileBytes)
				if readErr != nil {
					switch {
					case errors.Is(readErr, ErrFileTooLarge):
						*job.out = parseOutcome{
							skippedTooLarge: true,
							oversizedPath:   job.file.relPath,
						}
					case errors.Is(readErr, ErrBinaryFile):
						*job.out = parseOutcome{skippedBinary: true}
					case errors.Is(readErr, ErrSymlinkForbidden):
						*job.out = parseOutcome{skippedSymlink: true}
					case errors.Is(readErr, os.ErrNotExist):
						// File vanished transiently between walk and open.
						*job.out = parseOutcome{}
					default:
						*job.out = parseOutcome{
							file: FileSymbols{
								RelPath:       job.file.relPath,
								Language:      job.file.language,
								SizeBytes:     job.file.sizeBytes,
								HasParseError: true,
								ParseNote:     "read error",
							},
							indexed:  true,
							parseErr: true,
						}
					}
					return
				}

				wp, ok := parsers[job.file.language]
				if !ok {
					lang := loadGrammar(job.file.language)
					if lang == nil {
						*job.out = parseOutcome{}
						return
					}
					wp = workerParser{
						lang:   lang,
						parser: idx.newParser(lang),
					}
					parsers[job.file.language] = wp
				}

				fsym, stopKind, parseErr := idx.parseBytes(ctx, wp.parser, wp.lang, job.file.language, job.file.relPath, src)
				if errors.Is(parseErr, errParserPanic) {
					// Discard potentially corrupted parser state after panic recovery.
					delete(parsers, job.file.language)
				}
				if err := ctx.Err(); err != nil {
					*job.out = parseOutcome{fatalErr: err}
					return
				}
				outcome := parseOutcome{
					file:    fsym,
					indexed: true,
				}
				switch stopKind {
				case stopTimeout:
					outcome.timedOut = true
				case stopMemoryBudget:
					outcome.memoryBudgetHit = true
				}
				if fsym.HasParseError {
					outcome.parseErr = true
				}
				*job.out = outcome
			}

			for job := range jobs {
				runJob(job)
			}
		}()
	}

	// Process candidates in bounded deterministic chunks so hitting MaxTotalSymbols
	// stops reading/parsing early and caps peak Worker Host memory (T-06) while
	// preserving bit-for-bit identical output regardless of MaxWorkers.
	chunkSize := workerCount * 2
	if chunkSize < 8 {
		chunkSize = 8
	}
	if chunkSize > 16 {
		chunkSize = 16
	}

	files := make([]FileSymbols, 0, min(len(candidates), chunkSize))
	var fatalErr error

ChunkLoop:
	for start := 0; start < len(candidates); start += chunkSize {
		end := start + chunkSize
		if end > len(candidates) {
			end = len(candidates)
		}
		chunk := candidates[start:end]
		chunkResults := make([]parseOutcome, len(chunk))

		var chunkWG sync.WaitGroup
	FeedLoop:
		for i, cand := range chunk {
			chunkWG.Add(1)
			select {
			case <-ctx.Done():
				chunkWG.Done()
				break FeedLoop
			case jobs <- parseJob{out: &chunkResults[i], file: cand, done: &chunkWG}:
			}
		}
		chunkWG.Wait()

		if err := ctx.Err(); err != nil {
			fatalErr = err
			break ChunkLoop
		}

		for _, res := range chunkResults {
			if res.fatalErr != nil {
				fatalErr = res.fatalErr
				break ChunkLoop
			}
			if res.skippedTooLarge {
				stats.SkippedOversized++
				if res.oversizedPath != "" && len(stats.OversizedPaths) < MaxOversizedPathsRecorded {
					stats.OversizedPaths = append(stats.OversizedPaths, res.oversizedPath)
				}
				continue
			}
			if res.skippedBinary {
				stats.SkippedBinary++
				continue
			}
			if res.skippedSymlink {
				stats.SkippedSymlink++
				continue
			}
			if !res.indexed {
				continue
			}

			remaining := idx.cfg.MaxTotalSymbols - stats.TotalSymbols
			if remaining <= 0 && len(res.file.Symbols) > 0 {
				stats.TruncatedSymbols += len(res.file.Symbols)
				stats.SymbolCapReached = true
				break ChunkLoop
			}
			if len(res.file.Symbols) > remaining {
				stats.TruncatedSymbols += len(res.file.Symbols) - remaining
				stats.SymbolCapReached = true
				kept := make([]Symbol, remaining)
				copy(kept, res.file.Symbols[:remaining])
				res.file.Symbols = kept
			}

			if res.timedOut {
				stats.ParseTimeouts++
			}
			if res.memoryBudgetHit {
				stats.ParseMemoryBudgets++
			}
			if res.parseErr {
				stats.ParseErrors++
			}
			stats.IndexedFiles++
			stats.TotalSymbols += len(res.file.Symbols)
			files = append(files, res.file)

			if stats.SymbolCapReached {
				break ChunkLoop
			}
		}
	}

	close(jobs)
	wgWorkers.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fatalErr != nil {
		return nil, fatalErr
	}

	slices.SortFunc(files, func(a, b FileSymbols) int {
		return cmp.Compare(a.RelPath, b.RelPath)
	})
	slices.Sort(stats.OversizedPaths)

	return &RepoIndex{
		Files: files,
		Stats: stats,
	}, nil
}

// IndexFile validates relPath containment inside rootDir (blocking traversal,
// ignored directories, symlinks, and Windows NTFS junctions), enforces the
// pre-parse file size and binary guards, and extracts AST symbols for one file.
func (idx *Indexer) IndexFile(ctx context.Context, rootDir, relPath string) (FileSymbols, error) {
	if ctx == nil {
		return FileSymbols{}, fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return FileSymbols{}, err
	}

	realRoot, err := resolveRealRoot(rootDir)
	if err != nil {
		return FileSymbols{}, err
	}

	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return FileSymbols{}, fmt.Errorf("open repository root: %w", err)
	}
	defer func() {
		_ = root.Close()
	}()

	normRel, info, err := validateAndResolveFile(realRoot, relPath, idx.ignored)
	if err != nil {
		return FileSymbols{}, err
	}

	language, ok := DetectLanguage(normRel)
	if !ok {
		return FileSymbols{}, fmt.Errorf("%w: %s", ErrUnsupportedLanguage, normRel)
	}

	if info.Size() > idx.cfg.MaxFileBytes {
		return FileSymbols{}, fmt.Errorf("%w: %s (%d bytes > limit %d)", ErrFileTooLarge, normRel, info.Size(), idx.cfg.MaxFileBytes)
	}

	src, err := readSourceBounded(root, normRel, idx.cfg.MaxFileBytes)
	if err != nil {
		return FileSymbols{}, err
	}

	lang := loadGrammar(language)
	if lang == nil {
		return FileSymbols{}, fmt.Errorf("%w: %s", ErrUnsupportedLanguage, normRel)
	}
	p := idx.newParser(lang)

	fsym, stopKind, _ := idx.parseBytes(ctx, p, lang, language, normRel, src)
	return finalizeIndexFileResult(ctx, normRel, fsym, stopKind)
}

func finalizeIndexFileResult(ctx context.Context, normRel string, fsym FileSymbols, stopKind parseStopKind) (FileSymbols, error) {
	if err := ctx.Err(); err != nil {
		return FileSymbols{}, err
	}
	switch stopKind {
	case stopTimeout:
		return fsym, fmt.Errorf("%w: %s", ErrParseTimeout, normRel)
	case stopMemoryBudget:
		return fsym, fmt.Errorf("%w: %s", ErrParseMemoryBudget, normRel)
	case stopCanceled:
		return FileSymbols{}, context.Canceled
	default:
		// Partial or non-fatal syntax errors degrade gracefully with HasParseError set.
		return fsym, nil
	}
}

type parseStopKind uint8

const (
	stopNone parseStopKind = iota
	stopTimeout
	stopMemoryBudget
	stopCanceled
	stopOther
)

func (idx *Indexer) newParser(lang *gotreesitter.Language) *gotreesitter.Parser {
	p := gotreesitter.NewParser(lang)
	timeoutMicros := uint64(idx.cfg.ParseTimeout.Microseconds()) // #nosec G115 -- validated >= 1µs in Config.Validate.
	p.SetTimeoutMicros(timeoutMicros)
	p.SetMemoryBudgetBytes(idx.cfg.MemoryBudgetBytes)
	return p
}

func (idx *Indexer) parseBytes(
	ctx context.Context,
	p *gotreesitter.Parser,
	lang *gotreesitter.Language,
	language Language,
	relPath string,
	src []byte,
) (fsym FileSymbols, stopKind parseStopKind, parseErr error) {
	fsym = FileSymbols{
		RelPath:   relPath,
		Language:  language,
		SizeBytes: int64(len(src)),
	}
	if spec, ok := lookupLanguageSpec(language); ok && spec.defaultPackage != nil {
		fsym.Package = spec.defaultPackage(relPath)
	}

	// Recover any panic from pre-1.0 gotreesitter or AST extraction inside worker
	// goroutines. Registered first so LIFO defers (tree.Release, stopCancel) run
	// before recovery converts the panic into a structured parse error (Boundary 2).
	defer func() {
		if r := recover(); r != nil {
			fsym.Symbols = nil
			fsym.HasParseError = true
			fsym.ParseNote = "parser panic"
			stopKind = stopOther
			parseErr = fmt.Errorf("%w: %v", errParserPanic, r)
		}
	}()

	if err := ctx.Err(); err != nil {
		fsym.HasParseError = true
		fsym.ParseNote = "canceled"
		return fsym, stopCanceled, err
	}

	if len(src) == 0 {
		fsym.ParseNote = "empty file"
		return fsym, stopNone, nil
	}

	if idx.onBeforeParse != nil {
		idx.onBeforeParse(relPath)
	}

	// Bind context cancellation cooperatively to gotreesitter's cancellation flag.
	var cancelFlag uint32
	p.SetCancellationFlag(&cancelFlag)
	stopCancel := context.AfterFunc(ctx, func() {
		atomic.StoreUint32(&cancelFlag, 1)
	})
	defer func() {
		stopCancel()
		p.SetCancellationFlag(nil)
	}()

	tree, pErr := p.ParseStrict(src)
	if tree != nil {
		defer tree.Release()
	}

	stopKind = classifyStopReason(tree, pErr)

	// Extract all metadata and clone strings BEFORE deferred tree.Release().
	if tree != nil {
		if root := tree.RootNode(); root != nil {
			pkgName, syms := extractFileSymbols(root, lang, language, relPath, src)
			if pkgName != "" {
				fsym.Package = pkgName
			}
			fsym.Symbols = syms
			if root.HasError() {
				fsym.HasParseError = true
				fsym.ParseNote = "partial syntax error"
			}
		} else {
			fsym.ParseNote = "empty syntax tree"
		}
	}

	if note := parseNoteForStop(stopKind); note != "" {
		fsym.HasParseError = true
		fsym.ParseNote = note
	}

	if pErr != nil {
		fsym.HasParseError = true
		if fsym.ParseNote == "" {
			fsym.ParseNote = "parse stopped early"
		}
		return fsym, stopKind, pErr
	}

	return fsym, stopKind, nil
}

func parseNoteForStop(kind parseStopKind) string {
	switch kind {
	case stopTimeout:
		return "timeout"
	case stopMemoryBudget:
		return "memory_budget"
	case stopCanceled:
		return "canceled"
	default:
		return ""
	}
}

func classifyStopReason(tree *gotreesitter.Tree, parseErr error) parseStopKind {
	if stopErr, ok := errors.AsType[*gotreesitter.ParseStoppedEarlyError](parseErr); ok {
		return mapStopReason(stopErr.Reason)
	}
	if tree != nil {
		if r := mapStopReason(tree.ParseStopReason()); r != stopNone {
			return r
		}
		if r := mapStopReason(tree.RetryStopReason()); r != stopNone {
			return r
		}
	}
	if parseErr != nil {
		return stopOther
	}
	return stopNone
}

func mapStopReason(reason gotreesitter.ParseStopReason) parseStopKind {
	switch reason {
	case gotreesitter.ParseStopTimeout:
		return stopTimeout
	case gotreesitter.ParseStopMemoryBudget:
		return stopMemoryBudget
	case gotreesitter.ParseStopCancelled:
		return stopCanceled
	case gotreesitter.ParseStopNone, gotreesitter.ParseStopAccepted:
		return stopNone
	default:
		return stopOther
	}
}
