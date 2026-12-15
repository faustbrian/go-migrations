package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	migrations "github.com/faustbrian/go-migrations/v5"
)

const embedMigration = "-- +migrations Up\nCREATE TABLE widgets (id bigint);\n\n-- +migrations Down\nDROP TABLE widgets;\n"

func TestNewEmbedSourceLoadsSortedMigrations(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"db/migrations/000002_add_index.sql":      {Data: []byte("-- +migrations Up\nCREATE INDEX widgets_id ON widgets (id);\n\n-- +migrations Down\nDROP INDEX widgets_id;\n")},
		"db/migrations/000001_create_widgets.sql": {Data: []byte(embedMigration)},
	}
	source, err := migrations.NewEmbedSource(files, "db/migrations")
	if err != nil {
		t.Fatalf("NewEmbedSource() error = %v", err)
	}
	loaded, err := source.Load(context.Background())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(loaded) != 2 || loaded[0].Name() != "create_widgets" || loaded[1].Name() != "add_index" {
		t.Fatalf("Load() = %+v", loaded)
	}
	if !strings.Contains(loaded[0].UpSQL(), "CREATE TABLE widgets") || !strings.Contains(loaded[0].DownSQL(), "DROP TABLE widgets") {
		t.Fatalf("first migration SQL = %q / %q", loaded[0].UpSQL(), loaded[0].DownSQL())
	}
}

func TestNewEmbedSourceRejectsInvalidConstruction(t *testing.T) {
	t.Parallel()

	if _, err := migrations.NewEmbedSource(nil, "migrations"); !errors.Is(err, migrations.ErrInvalidSource) {
		t.Fatalf("NewEmbedSource(nil) error = %v, want ErrInvalidSource", err)
	}
	if _, err := migrations.NewEmbedSource(fstest.MapFS{}, "../migrations"); !errors.Is(err, migrations.ErrInvalidSource) {
		t.Fatalf("NewEmbedSource(invalid root) error = %v, want ErrInvalidSource", err)
	}
}

func TestNewEmbedSourceClassifiesLoadFailures(t *testing.T) {
	t.Parallel()

	tooMany := fstest.MapFS{}
	for index := range migrations.MaxMigrationFiles + 1 {
		tooMany[fmt.Sprintf("migrations/%06d_step.sql", index+1)] = &fstest.MapFile{Data: []byte(embedMigration)}
	}
	tests := map[string]struct {
		files fstest.MapFS
		root  string
		want  error
	}{
		"too many entries": {tooMany, "migrations", migrations.ErrSourceLimit},
		"oversized file": {fstest.MapFS{
			"migrations/000001_big.sql": {Data: make([]byte, migrations.MaxMigrationSourceBytes+1)},
		}, "migrations", migrations.ErrInvalidEncoding},
		"missing root": {fstest.MapFS{}, "migrations", migrations.ErrInvalidSource},
		"root is file": {fstest.MapFS{"migrations": {Data: []byte("x")}}, "migrations", migrations.ErrInvalidSource},
		"unexpected entry": {fstest.MapFS{
			"migrations/README.md": {Data: []byte("notes")},
		}, "migrations", migrations.ErrUnexpectedSourceEntry},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			source, err := migrations.NewEmbedSource(test.files, test.root)
			if err != nil {
				t.Fatalf("NewEmbedSource() error = %v", err)
			}
			if _, err := source.Load(context.Background()); !errors.Is(err, test.want) {
				t.Fatalf("Load() error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestNewEmbedSourceHonorsCanceledContext(t *testing.T) {
	t.Parallel()

	source, err := migrations.NewEmbedSource(fstest.MapFS{"migrations/000001_create_widgets.sql": {Data: []byte(embedMigration)}}, "migrations")
	if err != nil {
		t.Fatalf("NewEmbedSource() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := source.Load(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Load(canceled) error = %v, want context.Canceled", err)
	}
}
