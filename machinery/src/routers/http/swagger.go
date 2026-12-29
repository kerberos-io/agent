package http

import (
	"context"
	"io/fs"
	stdhttp "net/http"
	"os"
	"strings"

	swaggerUI "github.com/swaggo/files/v2"
	"golang.org/x/net/webdav"
)

// swaggerFiles serves the files of the Swagger UI from the program itself. The
// handler of github.com/swaggo/files v1 does the same from a 9 MB copy in memory.
func swaggerFiles() *webdav.Handler {
	return &webdav.Handler{FileSystem: readOnlyFiles{swaggerUI.FS}, LockSystem: webdav.NewMemLS()}
}

// readOnlyFiles is a file system of io/fs for a webdav.Handler that only
// answers GET requests.
type readOnlyFiles struct{ files fs.FS }

type readOnlyFile struct{ stdhttp.File }

func (readOnlyFile) Write([]byte) (int, error) { return 0, os.ErrPermission }

func (f readOnlyFiles) OpenFile(_ context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	if flag != os.O_RDONLY {
		return nil, os.ErrPermission
	}
	file, err := stdhttp.FS(f.files).Open("/" + strings.TrimPrefix(name, "/"))
	if err != nil {
		return nil, err
	}
	return readOnlyFile{file}, nil
}

func (f readOnlyFiles) Stat(_ context.Context, name string) (os.FileInfo, error) {
	return fs.Stat(f.files, strings.TrimPrefix(name, "/"))
}

func (readOnlyFiles) Mkdir(context.Context, string, os.FileMode) error { return os.ErrPermission }
func (readOnlyFiles) RemoveAll(context.Context, string) error          { return os.ErrPermission }
func (readOnlyFiles) Rename(context.Context, string, string) error     { return os.ErrPermission }
