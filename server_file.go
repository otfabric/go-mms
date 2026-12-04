// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sync"
	"time"

	"github.com/otfabric/go-mms/internal/asn1util"
	"github.com/otfabric/go-mms/internal/pdu"
	"github.com/otfabric/go-mms/internal/serverconn"
)

// frsm tracks state for one open file handle (File Read State Machine).
type frsm struct {
	id     int32
	handle FileHandle
	path   string
}

// frsmTable manages per-connection open file handles. The server
// allocates a table per ServerConn; the table is cleaned up when
// the connection closes.
type frsmTable struct {
	mu      sync.RWMutex
	entries map[int32]*frsm
	nextID  int32
}

func newFRSMTable() *frsmTable {
	return &frsmTable{entries: make(map[int32]*frsm)}
}

func (t *frsmTable) alloc(path string, handle FileHandle) int32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	id := t.nextID
	t.entries[id] = &frsm{id: id, handle: handle, path: path}
	return id
}

// count returns the number of open handles.
func (t *frsmTable) count() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.entries)
}

func (t *frsmTable) get(id int32) (*frsm, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	f, ok := t.entries[id]
	return f, ok
}

func (t *frsmTable) remove(id int32) (*frsm, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f, ok := t.entries[id]
	if ok {
		delete(t.entries, id)
	}
	return f, ok
}

// closeAll closes every handle still open when the association ends. The
// handles are taken out of the table under its lock and closed after it
// is released, so no FileProvider.Close runs under the lock. A Close that
// panics is logged and the others are closed; one that calls
// runtime.Goexit is logged by the association's end, and the others are
// still closed before the goroutine ends.
func (t *frsmTable) closeAll(logger *slog.Logger, provider FileProvider) {
	t.mu.Lock()
	handles := make([]FileHandle, 0, len(t.entries))
	for _, f := range t.entries {
		handles = append(handles, f.handle)
	}
	t.entries = nil
	t.mu.Unlock()

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	closeHandles(cleanupCtx, logger, provider, handles)
}

// closeHandles calls provider.Close for each handle in order. When one
// call does not return (runtime.Goexit), a deferred call closes the
// handles after it before the goroutine ends.
func closeHandles(ctx context.Context, logger *slog.Logger, provider FileProvider, handles []FileHandle) {
	for i, h := range handles {
		returned := false
		func() {
			defer func() {
				if !returned {
					closeHandles(ctx, logger, provider, handles[i+1:])
				}
			}()
			_ = guard(logger, "FileProvider.Close", func() { _ = provider.Close(ctx, h) })
			returned = true
		}()
	}
}

// serverConnCtxKey is used internally to propagate the per-connection
// *ServerConn through the request context. This is an internal
// implementation detail — file handlers need access to the FRSM table
// on the connection. Avoid spreading this pattern; if more per-connection
// services appear, consider passing *ServerConn explicitly.
type serverConnCtxKey struct{}

func serverConnFromCtx(ctx context.Context) *ServerConn {
	sc, _ := ctx.Value(serverConnCtxKey{}).(*ServerConn)
	return sc
}

// ServerConnFromContext extracts the server-side connection from the
// request context. The connection is available in callbacks that receive
// a context from an active MMS service request (e.g. variable read/write
// handlers, write interceptors). Returns nil if no connection is present.
func ServerConnFromContext(ctx context.Context) *ServerConn {
	return serverConnFromCtx(ctx)
}

// --- File service handlers ---

func (s *Server) handleFileOpen(ctx context.Context, body []byte) (int, bool, []byte, error) {
	if s.fileProvider == nil {
		return 0, false, nil, errServiceUnsupported
	}

	req, err := pdu.UnmarshalFileOpenRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}

	sc := serverConnFromCtx(ctx)
	if sc == nil {
		return 0, false, nil, fmt.Errorf("no server connection in context")
	}
	// The association already holds the configured number of open
	// files: refused before the provider opens another one, with
	// ServiceError resource / capability-unavailable (ISO 9506-2 clause
	// 7.4.1, Resource class).
	if limit := s.limits.openFiles; limit < 0 || sc.frsmTable.count() >= limit {
		return 0, false, nil, errCapabilityUnavailable
	}
	if reason := s.authorizeFile(ctx, ServiceFileOpen, req.FileName); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	handle, attrs, err := s.fileProvider.Open(ctx, req.FileName)
	if err != nil {
		return 0, false, nil, fileError(err)
	}

	if req.InitialPosition > 0 {
		if err := s.skipOpened(ctx, handle, int64(req.InitialPosition), attrs.Size); err != nil {
			return 0, false, nil, err
		}
	}

	frsmID := sc.frsmTable.alloc(req.FileName, handle)

	payload, err := pdu.MarshalFileOpenResponse(frsmID, attrs.Size, attrs.LastModified)
	if err == nil && len(payload) > s.responseBudget(ctx) {
		// The client cannot learn the handle: it is not kept open.
		err = errPDUSize
	}
	if err != nil {
		sc.frsmTable.remove(frsmID)
		_ = s.fileProvider.Close(ctx, handle)
		if errors.Is(err, errPDUSize) {
			return 0, false, nil, err
		}
		return 0, false, nil, fmt.Errorf("marshal file-open response: %w", err)
	}
	return asn1util.TagNumFileOpen, true, payload, nil
}

// skipOpened skips a handle FileOpen opened to its initialPosition. When
// the skip fails, or a FileProvider.Read does not return normally, the
// handle is closed: the client never learns it.
func (s *Server) skipOpened(ctx context.Context, handle FileHandle, n, size int64) (err error) {
	returned := false
	defer func() {
		if !returned || err != nil {
			_ = s.fileProvider.Close(ctx, handle)
		}
	}()
	err = s.skipFileBytes(ctx, handle, n, size)
	returned = true
	return err
}

// skipFileBytes advances a freshly opened handle to the FileOpen
// initialPosition by reading and discarding through the provider.
func (s *Server) skipFileBytes(ctx context.Context, handle FileHandle, n, size int64) error {
	if n > size {
		return &serverconn.ServiceError{ErrorClass: fileErrClassFile, ErrorCode: fileErrPositionInvalid}
	}
	for n > 0 {
		if err := requestEnded(ctx); err != nil {
			return err
		}
		chunk := min(n, int64(64*1024))
		data, more, err := s.fileProvider.Read(ctx, handle, int(chunk))
		if err != nil {
			return fileError(err)
		}
		n -= int64(len(data))
		if n > 0 && (!more || len(data) == 0) {
			return &serverconn.ServiceError{ErrorClass: fileErrClassFile, ErrorCode: fileErrPositionInvalid}
		}
	}
	return nil
}

func (s *Server) handleFileRead(ctx context.Context, body []byte) (int, bool, []byte, error) {
	if s.fileProvider == nil {
		return 0, false, nil, errServiceUnsupported
	}

	frsmID, err := pdu.UnmarshalFileReadRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}

	sc := serverConnFromCtx(ctx)
	if sc == nil {
		return 0, false, nil, fmt.Errorf("no server connection in context")
	}
	f, ok := sc.frsmTable.get(frsmID)
	if reason := s.authorizeFRSM(ctx, ServiceFileRead, frsmID, f, ok); reason != nil {
		return 0, false, nil, refusal(reason)
	}
	if !ok {
		return 0, false, nil, &serverconn.ServiceError{ErrorClass: fileErrClassFile, ErrorCode: fileErrOther}
	}

	// FileRead-Response payload: fileData [0] (tag + up to 4 length
	// bytes) and moreFollows [1] (3 bytes). A PDU size without room for
	// one octet of data is answered with ServiceError service pdu-size;
	// the provider is never asked for fewer than one octet.
	maxBytes := s.responseBudget(ctx) - 8
	if maxBytes < 1 {
		return 0, false, nil, errPDUSize
	}
	data, moreFollows, err := s.fileProvider.Read(ctx, f.handle, maxBytes)
	if err != nil {
		return 0, false, nil, fileError(err)
	}

	payload, err := pdu.MarshalFileReadResponse(data, moreFollows)
	if err != nil {
		return 0, false, nil, fmt.Errorf("marshal file-read response: %w", err)
	}
	return asn1util.TagNumFileRead, true, payload, nil
}

//nolint:unparam // no response payload; signature required by dispatch pattern
func (s *Server) handleFileClose(ctx context.Context, body []byte) (int, bool, []byte, error) {
	if s.fileProvider == nil {
		return 0, false, nil, errServiceUnsupported
	}

	frsmID, err := pdu.UnmarshalFileCloseRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}

	sc := serverConnFromCtx(ctx)
	if sc == nil {
		return 0, false, nil, fmt.Errorf("no server connection in context")
	}
	f, ok := sc.frsmTable.get(frsmID)
	if reason := s.authorizeFRSM(ctx, ServiceFileClose, frsmID, f, ok); reason != nil {
		return 0, false, nil, refusal(reason)
	}
	f, ok = sc.frsmTable.remove(frsmID)
	if !ok {
		return 0, false, nil, &serverconn.ServiceError{ErrorClass: fileErrClassFile, ErrorCode: fileErrOther}
	}

	if err := s.fileProvider.Close(ctx, f.handle); err != nil {
		return 0, false, nil, fileError(err)
	}

	return asn1util.TagNumFileClose, false, nil, nil
}

//nolint:unparam // no response payload; signature required by dispatch pattern
func (s *Server) handleFileDelete(ctx context.Context, body []byte) (int, bool, []byte, error) {
	if s.fileProvider == nil {
		return 0, false, nil, errServiceUnsupported
	}

	fileName, err := pdu.UnmarshalFileDeleteRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorizeFile(ctx, ServiceFileDelete, fileName); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	if err := s.fileProvider.Delete(ctx, fileName); err != nil {
		return 0, false, nil, fileError(err)
	}

	return asn1util.TagNumFileDelete, false, nil, nil
}

//nolint:unparam // no response payload; signature required by dispatch pattern
func (s *Server) handleFileRename(ctx context.Context, body []byte) (int, bool, []byte, error) {
	if s.fileProvider == nil {
		return 0, false, nil, errServiceUnsupported
	}

	req, err := pdu.UnmarshalFileRenameRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorizeFile(ctx, ServiceFileRename, req.CurrentFileName, req.NewFileName); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	if err := s.fileProvider.Rename(ctx, req.CurrentFileName, req.NewFileName); err != nil {
		return 0, false, nil, fileError(err)
	}

	return asn1util.TagNumFileRename, false, nil, nil
}

//nolint:unparam // no response payload; signature required by dispatch pattern
func (s *Server) handleObtainFile(ctx context.Context, body []byte) (int, bool, []byte, error) {
	if s.fileProvider == nil {
		return 0, false, nil, errServiceUnsupported
	}

	req, err := pdu.UnmarshalObtainFileRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorizeFile(ctx, ServiceObtainFile, req.SourceFile, req.DestinationFile); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	if err := s.fileProvider.ObtainFile(ctx, req.SourceFile, req.DestinationFile); err != nil {
		return 0, false, nil, fileError(err)
	}

	return asn1util.TagNumObtainFile, false, nil, nil
}

func (s *Server) handleFileDirectory(ctx context.Context, body []byte) (int, bool, []byte, error) {
	if s.fileProvider == nil {
		return 0, false, nil, errServiceUnsupported
	}

	req, err := pdu.UnmarshalFileDirectoryRequest(body)
	if err != nil {
		return 0, false, nil, errInvalidRequest
	}
	if reason := s.authorizeFile(ctx, ServiceFileDirectory, req.FileSpec); reason != nil {
		return 0, false, nil, refusal(reason)
	}

	listResult, err := s.fileProvider.List(ctx, FileListRequest{
		FileSpec:      req.FileSpec,
		ContinueAfter: req.ContinueAfter,
	})
	if err != nil {
		return 0, false, nil, fileError(err)
	}

	wireEntries := make([]pdu.FileDirectoryEntry, len(listResult.Entries))
	for i, e := range listResult.Entries {
		wireEntries[i] = pdu.FileDirectoryEntry{
			FileName:     e.Name,
			Size:         e.Size,
			LastModified: e.LastModified,
		}
	}

	// Entries beyond the negotiated PDU size are left for the client's
	// next request (continueAfter = last returned name).
	payload, err := fitList(len(wireEntries), s.responseBudget(ctx), func(k int, truncated bool) ([]byte, error) {
		return pdu.MarshalFileDirectoryResponse(wireEntries[:k], truncated || listResult.MoreFollows)
	})
	if err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return 0, false, nil, err
		}
		return 0, false, nil, fmt.Errorf("marshal file-directory response: %w", err)
	}
	return asn1util.TagNumFileDirectory, true, payload, nil
}

const (
	fileErrClassFile        = int(ErrorClassFile)
	fileErrOther            = 0
	fileErrPositionInvalid  = 5
	fileErrFileAccessDenied = 6
	fileErrFileNonExistent  = 7
)

// ErrFileAccessDenied may be returned by [FileProvider] implementations
// to signal a permission error. The server maps it to MMS error class
// "file", code "file-access-denied".
var ErrFileAccessDenied = errors.New("mms: file access denied")

// authorizeFile asks the Authorizer about a file service on files.
func (s *Server) authorizeFile(ctx context.Context, svc Service, files ...string) error {
	if s.authorizer == nil {
		return nil
	}
	return s.authorize(ctx, svc, func(r *AuthorizationRequest) { r.Files = files })
}

// authorizeFRSM asks the Authorizer about a FileRead or FileClose of the
// FRSM id, which is f when ok.
func (s *Server) authorizeFRSM(ctx context.Context, svc Service, id int32, f *frsm, ok bool) error {
	return s.authorize(ctx, svc, func(r *AuthorizationRequest) {
		r.FRSM = id
		if ok {
			r.Files = []string{f.path}
		}
	})
}

func fileError(err error) error {
	code := fileErrOther
	switch {
	case errors.Is(err, fs.ErrNotExist):
		code = fileErrFileNonExistent
	case errors.Is(err, fs.ErrPermission), errors.Is(err, ErrFileAccessDenied):
		code = fileErrFileAccessDenied
	}
	return &serverconn.ServiceError{ErrorClass: fileErrClassFile, ErrorCode: code}
}

// --- Public file types ---

// FileHandle is an opaque handle returned by [FileProvider.Open].
// The handle is valid until [FileProvider.Close] is called.
type FileHandle any

// FileEntry describes one file in a directory listing. Name is sent as
// is; the server does not interpret path separators.
type FileEntry struct {
	Name string
	Size int64
	// LastModified is omitted from the response when it is the zero time.
	LastModified time.Time
}

// FileProvider is the server-side abstraction for MMS file services.
// Implementations back the FileOpen/Read/Close/Delete/Directory
// protocol services. The server does not access the filesystem
// directly; all I/O goes through this interface.
//
// Provider errors are mapped to MMS service errors by the server:
//   - [fs.ErrNotExist] → file-non-existent
//   - [fs.ErrPermission] or [ErrFileAccessDenied] → file-access-denied
//   - all other errors → other
type FileProvider interface {
	// List returns entries matching the request's FileSpec, with
	// optional pagination via ContinueAfter and MaxEntries.
	List(ctx context.Context, req FileListRequest) (*FileListResult, error)

	Open(ctx context.Context, path string) (FileHandle, FileAttributes, error)

	// Read returns the next chunk of data from handle, up to maxBytes.
	// maxBytes is at least 1: the server answers a FileRead with
	// ServiceError service pdu-size, without calling Read, when the
	// negotiated PDU size leaves no room for file data.
	// On the final (or only) chunk the implementation must return
	// moreFollows=false with a nil error. Returning io.EOF is treated
	// as a provider error; use moreFollows=false to signal end-of-file.
	Read(ctx context.Context, handle FileHandle, maxBytes int) (data []byte, moreFollows bool, err error)

	Close(ctx context.Context, handle FileHandle) error
	Delete(ctx context.Context, path string) error

	// Rename renames a file. Implementations should return
	// [fs.ErrNotExist] if the source does not exist.
	Rename(ctx context.Context, currentName, newName string) error

	// ObtainFile copies sourceFile to destinationFile on the server.
	// Implementations may return [fs.ErrNotExist] if the source does
	// not exist, or [ErrFileAccessDenied] for permission errors.
	// Returning nil indicates success.
	ObtainFile(ctx context.Context, sourceFile, destinationFile string) error
}

// FileAttributes describes file metadata returned when opening a file.
type FileAttributes struct {
	Size int64
	// LastModified is omitted from the response when it is the zero time.
	LastModified time.Time
}
