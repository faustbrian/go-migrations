package migrations

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"
)

var errEmbedTest = errors.New("embed test failure")

// faultFS returns one scripted file for every Open call.
type faultFS struct{ file fs.File }

func (filesystem faultFS) Open(string) (fs.File, error) { return filesystem.file, nil }

type faultFile struct {
	readDirErr error
	statErr    error
	readErr    error
	closeErr   error
	size       int64
	data       []byte
}

func (file *faultFile) Stat() (fs.FileInfo, error) {
	if file.statErr != nil {
		return nil, file.statErr
	}
	return faultInfo{size: file.size}, nil
}

func (file *faultFile) Read(buffer []byte) (int, error) {
	if file.readErr != nil {
		return 0, file.readErr
	}
	if len(file.data) == 0 {
		return 0, io.EOF
	}
	count := copy(buffer, file.data)
	file.data = file.data[count:]
	return count, nil
}

func (file *faultFile) Close() error { return file.closeErr }

func (file *faultFile) ReadDir(int) ([]fs.DirEntry, error) {
	if file.readDirErr != nil {
		return nil, file.readDirErr
	}
	return nil, io.EOF
}

type faultInfo struct{ size int64 }

func (info faultInfo) Name() string       { return "file" }
func (info faultInfo) Size() int64        { return info.size }
func (info faultInfo) Mode() fs.FileMode  { return 0 }
func (info faultInfo) ModTime() time.Time { return time.Time{} }
func (info faultInfo) IsDir() bool        { return false }
func (info faultInfo) Sys() any           { return nil }

var embedLimits = SourceDirectoryLimits{MaxEntries: 2, MaxNameBytes: 64, MaxTotalNameBytes: 128}

func TestEmbedFileSystemReadDirReportsProviderFailures(t *testing.T) {
	t.Parallel()

	for name, file := range map[string]*faultFile{
		"read dir": {readDirErr: errEmbedTest},
		"close":    {closeErr: errEmbedTest},
	} {
		if _, err := (embedFileSystem{files: faultFS{file: file}}).ReadDir(context.Background(), ".", embedLimits); !errors.Is(err, errEmbedTest) {
			t.Errorf("%s: ReadDir() error = %v, want provider error", name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (embedFileSystem{files: fstest.MapFS{}}).ReadDir(ctx, ".", embedLimits); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadDir(canceled) error = %v", err)
	}
}

func TestEmbedFileSystemReadDirEnforcesEveryLimit(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		files  fstest.MapFS
		limits SourceDirectoryLimits
	}{
		"entries":     {fstest.MapFS{"a": {}, "b": {}, "c": {}}, SourceDirectoryLimits{MaxEntries: 2, MaxNameBytes: 8, MaxTotalNameBytes: 8}},
		"name":        {fstest.MapFS{"abcdefghi": {}}, SourceDirectoryLimits{MaxEntries: 2, MaxNameBytes: 8, MaxTotalNameBytes: 64}},
		"total names": {fstest.MapFS{"aaaa": {}, "bbbb": {}}, SourceDirectoryLimits{MaxEntries: 2, MaxNameBytes: 8, MaxTotalNameBytes: 7}},
	} {
		if _, err := (embedFileSystem{files: test.files}).ReadDir(context.Background(), ".", test.limits); !errors.Is(err, ErrSourceLimit) {
			t.Errorf("%s: ReadDir() error = %v, want ErrSourceLimit", name, err)
		}
	}
}

func TestEmbedFileSystemReadFileReportsFailuresAndBounds(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		file *faultFile
		want error
	}{
		"stat":             {&faultFile{statErr: errEmbedTest}, errEmbedTest},
		"read":             {&faultFile{readErr: errEmbedTest}, errEmbedTest},
		"close":            {&faultFile{closeErr: errEmbedTest, data: []byte("ok")}, errEmbedTest},
		"stat size":        {&faultFile{size: 5}, ErrInvalidEncoding},
		"understated size": {&faultFile{size: 1, data: []byte("12345")}, ErrInvalidEncoding},
	} {
		if _, err := (embedFileSystem{files: faultFS{file: test.file}}).ReadFile(context.Background(), "file", 4); !errors.Is(err, test.want) {
			t.Errorf("%s: ReadFile() error = %v, want %v", name, err, test.want)
		}
	}
	if _, err := (embedFileSystem{files: fstest.MapFS{}}).ReadFile(context.Background(), "missing", 4); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadFile(missing) error = %v, want fs.ErrNotExist", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (embedFileSystem{files: fstest.MapFS{}}).ReadFile(ctx, "file", 4); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadFile(canceled) error = %v", err)
	}
	contents, err := (embedFileSystem{files: fstest.MapFS{"file": {Data: []byte("1234")}}}).ReadFile(context.Background(), "file", 4)
	if err != nil || string(contents) != "1234" {
		t.Errorf("ReadFile(at limit) = %q, %v", contents, err)
	}
}

func TestEmbedFileSystemReadDirChecksCancellationBetweenBatches(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{}
	for index := range embedReadDirBatch + 1 {
		files[fmt.Sprintf("%06d_step.sql", index+1)] = &fstest.MapFile{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	counting := &batchCountingFS{FS: files, afterFirstBatch: cancel}
	_, err := (embedFileSystem{files: counting}).ReadDir(ctx, ".", SourceDirectoryLimits{
		MaxEntries: 1000, MaxNameBytes: 64, MaxTotalNameBytes: 1 << 20,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadDir(canceled after first batch) error = %v, want context.Canceled", err)
	}
	if counting.batches != 1 {
		t.Fatalf("ReadDir read %d batches after cancellation, want 1", counting.batches)
	}
}

// batchCountingFS wraps the root directory so the test observes each ReadDir
// batch and can cancel after the first one.
type batchCountingFS struct {
	fs.FS
	afterFirstBatch context.CancelFunc
	batches         int
}

func (filesystem *batchCountingFS) Open(name string) (fs.File, error) {
	file, err := filesystem.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return &batchCountingDir{ReadDirFile: file.(fs.ReadDirFile), owner: filesystem}, nil
}

type batchCountingDir struct {
	fs.ReadDirFile
	owner *batchCountingFS
}

func (directory *batchCountingDir) ReadDir(count int) ([]fs.DirEntry, error) {
	directory.owner.batches++
	entries, err := directory.ReadDirFile.ReadDir(count)
	if directory.owner.batches == 1 {
		directory.owner.afterFirstBatch()
	}
	return entries, err
}
