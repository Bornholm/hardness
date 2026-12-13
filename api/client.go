package api

import (
	"errors"
	"fmt"
)

// Caller sends one request to a session, in this process or in a WebAssembly
// module, and returns its response with its payload. Its error is the one of
// the transport: a request the session refused comes back with OK false.
type Caller func(Request) (Response, error)

// Contents maps the path of a file to its content.
type Contents map[string][]byte

// ReadSnapshot reads the description of the files of a session, then their
// content, ChunkBytes at a time. No other request may reach the session
// meanwhile: the files would not be those of the snapshot.
func ReadSnapshot(call Caller) (*Snapshot, Contents, error) {
	res, err := do(call, Request{Op: "snapshot"})
	if err != nil {
		return nil, nil, err
	}
	if res.Snapshot == nil {
		return nil, nil, errors.New("snapshot: no snapshot in the response")
	}
	contents, err := readContents(call, res.Snapshot.Entries, res.Snapshot.Generation)
	return res.Snapshot, contents, err
}

// ReadChanges is ReadSnapshot for what changed after generation since.
func ReadChanges(call Caller, since uint64) (*ChangeSet, Contents, error) {
	res, err := do(call, Request{Op: "changes", Since: since})
	if err != nil {
		return nil, nil, err
	}
	if res.Changes == nil {
		return nil, nil, errors.New("changes: no changes in the response")
	}
	contents, err := readContents(call, res.Changes.Upserts, res.Changes.Generation)
	return res.Changes, contents, err
}

func readContents(call Caller, entries []SnapshotEntry, generation uint64) (Contents, error) {
	contents := Contents{}
	for _, entry := range entries {
		if entry.IsDir {
			continue
		}
		// The size comes from the session: it is checked as the parts
		// arrive, not trusted for an allocation.
		data := make([]byte, 0, min(max(entry.Size, 0), ChunkBytes))
		for int64(len(data)) < entry.Size {
			res, err := do(call, Request{Op: "read_chunk", Path: entry.Path, Offset: int64(len(data)), Length: ChunkBytes})
			if err != nil {
				return nil, err
			}
			if res.Generation != generation || len(res.Payload) == 0 || int64(len(data)+len(res.Payload)) > entry.Size {
				return nil, fmt.Errorf("read_chunk %s: the file changed while it was read", entry.Path)
			}
			data = append(data, res.Payload...)
		}
		contents[entry.Path] = data
	}
	return contents, nil
}

// Restore brings back the files of a snapshot, whose content is in
// contents, in place of those of the session: see restore_commit. The size
// of each file is taken from contents, which must hold every file of the
// snapshot, empty ones included. It returns the response of restore_commit.
func Restore(call Caller, snapshot *Snapshot, contents Contents) (Response, error) {
	sized := *snapshot
	sized.Entries = make([]SnapshotEntry, len(snapshot.Entries))
	for i, entry := range snapshot.Entries {
		if !entry.IsDir {
			data, ok := contents[entry.Path]
			if !ok {
				return Response{}, fmt.Errorf("restore: no content for %s", entry.Path)
			}
			entry.Size = int64(len(data))
		}
		sized.Entries[i] = entry
	}
	if _, err := do(call, Request{Op: "restore_begin", Snapshot: &sized}); err != nil {
		return Response{}, err
	}
	for _, entry := range sized.Entries {
		data := contents[entry.Path]
		for off := 0; off < len(data) && !entry.IsDir; off += ChunkBytes {
			chunk := data[off:min(off+ChunkBytes, len(data))]
			if _, err := do(call, Request{Op: "restore_write", Path: entry.Path, Offset: int64(off), Payload: chunk}); err != nil {
				return Response{}, err
			}
		}
	}
	return do(call, Request{Op: "restore_commit"})
}

// do sends a request and turns a refusal into an error.
func do(call Caller, req Request) (Response, error) {
	res, err := call(req)
	if err != nil {
		return res, err
	}
	if !res.OK {
		return res, RequestError(res.Error)
	}
	return res, nil
}

// RequestError is the error of a request the session refused.
type RequestError string

func (e RequestError) Error() string { return string(e) }
