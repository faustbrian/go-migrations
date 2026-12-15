package migrations

import (
	"context"
	"errors"
	"io"
	"io/fs"
)

// embedReadDirBatch bounds directory entries read per ReadDir call.
const embedReadDirBatch = 256

// NewEmbedSource constructs an FSSource over an immutable fs.FS, such as an
// embed.FS or fstest.MapFS, rooted at a valid fs.ValidPath directory. It
// enforces the directory and file budgets of SourceFileSystem: directory
// entries are read in bounded batches, and file sizes are checked through
// fs.Stat and a limited read before contents are retained. Context
// cancellation is checked between operations but cannot interrupt a blocking
// fs.FS call, so use it for compiler-embedded or in-memory files, not for a
// slow or untrusted disk or network filesystem. Options are those of
// NewFSSource.
func NewEmbedSource(files fs.FS, root string, options ...FSSourceOption) (*FSSource, error) {
	if files == nil {
		return nil, ErrInvalidSource
	}

	return NewFSSource(embedFileSystem{files: files}, root, options...)
}

type embedFileSystem struct {
	files fs.FS
}

func (filesystem embedFileSystem) ReadDir(
	ctx context.Context,
	root string,
	limits SourceDirectoryLimits,
) (entries []SourceEntry, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	directory, err := filesystem.files.Open(root)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	reader, ok := directory.(fs.ReadDirFile)
	if !ok {
		return nil, ErrInvalidSource
	}

	totalNameBytes := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, readErr := reader.ReadDir(embedReadDirBatch)
		for _, entry := range batch {
			name := entry.Name()
			if len(entries) == limits.MaxEntries ||
				len(name) > limits.MaxNameBytes ||
				len(name) > limits.MaxTotalNameBytes-totalNameBytes {
				return nil, ErrSourceLimit
			}
			totalNameBytes += len(name)
			entries = append(entries, SourceEntry{Name: name, Directory: entry.IsDir()})
		}
		if errors.Is(readErr, io.EOF) {
			return entries, ctx.Err()
		}
		if readErr != nil {
			return nil, readErr
		}
	}
}

func (filesystem embedFileSystem) ReadFile(ctx context.Context, name string, maxBytes int) (contents []byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := filesystem.files.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > int64(maxBytes) {
		return nil, ErrInvalidEncoding
	}
	contents, err = io.ReadAll(io.LimitReader(file, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(contents) > maxBytes {
		return nil, ErrInvalidEncoding
	}

	return contents, ctx.Err()
}
