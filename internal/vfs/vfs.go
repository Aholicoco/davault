package vfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/davault/davault/internal/engine"
	"github.com/davault/davault/internal/meta"
	"github.com/google/uuid"
	"golang.org/x/net/webdav"
)

// VFS implements webdav.FileSystem backed by SQLite metadata, local hot storage, and transparent remote recall.
type VFS struct {
	store      *meta.Store
	engine     *engine.Engine
	localDir   string
	tempDir    string
	rootPrefix string
	actor      string
	canWrite   bool
}

func New(store *meta.Store, eng *engine.Engine, localDir, tempDir, rootPrefix, actor string, canWrite bool) *VFS {
	rp := meta.CleanPath(rootPrefix)
	return &VFS{
		store:      store,
		engine:     eng,
		localDir:   localDir,
		tempDir:    tempDir,
		rootPrefix: rp,
		actor:      actor,
		canWrite:   canWrite,
	}
}

func (v *VFS) resolvePath(name string) (string, error) {
	slash := strings.ReplaceAll(name, "\\", "/")
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "", os.ErrPermission
		}
	}
	sub := meta.CleanPath(slash)
	if v.rootPrefix == "/" {
		return sub, nil
	}
	if sub == "/" {
		return v.rootPrefix, nil
	}
	return meta.CleanPath(v.rootPrefix + sub), nil
}

func (v *VFS) localPath(relPath string) string {
	return filepath.Join(v.localDir, filepath.FromSlash(relPath))
}

func (v *VFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	if !v.canWrite {
		return os.ErrPermission
	}
	vp, err := v.resolvePath(name)
	if err != nil {
		return err
	}
	if vp == "/" {
		return nil
	}
	if existing, err := v.store.GetNodeByPath(ctx, vp); err == nil {
		if existing.IsDir {
			return os.ErrExist
		}
		return errors.New("path exists and is a file")
	}
	if err := os.MkdirAll(v.localPath(meta.RelPath(vp)), 0o755); err != nil {
		return err
	}
	if _, err := v.store.EnsureDirChain(ctx, vp); err != nil {
		return err
	}
	_ = v.store.AppendAuditLog(ctx, v.actor, "MKDIR", vp, "")
	return nil
}

func (v *VFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	vp, err := v.resolvePath(name)
	if err != nil {
		return nil, err
	}
	node, err := v.store.GetNodeByPath(ctx, vp)
	if err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	return v.nodeInfo(ctx, node)
}

func (v *VFS) nodeInfo(ctx context.Context, node *meta.Node) (*nodeFileInfo, error) {
	fi := &nodeFileInfo{
		name:    node.Name,
		isDir:   node.IsDir,
		modTime: node.Mtime,
	}
	if node.Path == "/" {
		fi.name = "/"
	}
	if !node.IsDir && node.CurrentVersionID != "" {
		ver, err := v.store.GetVersionByID(ctx, node.CurrentVersionID)
		if err == nil {
			fi.size = ver.Size
			fi.sha256 = ver.SHA256
		}
	}
	return fi, nil
}

func (v *VFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	vp, err := v.resolvePath(name)
	if err != nil {
		return nil, err
	}
	isWrite := flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0

	if isWrite {
		if !v.canWrite {
			return nil, os.ErrPermission
		}
		if vp == "/" {
			return nil, os.ErrPermission
		}
		if existing, err := v.store.GetNodeByPath(ctx, vp); err == nil && existing.IsDir {
			return nil, errors.New("cannot open directory for writing")
		} else if err == nil && flag&os.O_EXCL != 0 && flag&os.O_CREATE != 0 {
			return nil, os.ErrExist
		}
		if err := os.MkdirAll(v.tempDir, 0o755); err != nil {
			return nil, err
		}
		tmpPath := filepath.Join(v.tempDir, "upload_"+uuid.NewString())
		tmpFile, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			return nil, err
		}
		return &vfsWriteFile{
			ctx:     ctx,
			vfs:     v,
			vPath:   vp,
			tmpPath: tmpPath,
			file:    tmpFile,
		}, nil
	}

	// Read path.
	node, err := v.store.GetNodeByPath(ctx, vp)
	if err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	if node.IsDir {
		return &vfsDir{
			ctx:   ctx,
			vfs:   v,
			node:  node,
			vPath: vp,
		}, nil
	}
	if node.CurrentVersionID == "" {
		return nil, os.ErrNotExist
	}
	ver, err := v.store.GetVersionByID(ctx, node.CurrentVersionID)
	if err != nil {
		return nil, err
	}

	localFile := v.localPath(ver.LocalRelPath)
	needRecall := ver.LocalState != meta.LocalStateHot
	if !needRecall {
		if _, err := os.Stat(localFile); err != nil {
			needRecall = true
		}
	}
	if needRecall {
		restored, err := v.engine.Recall.RestoreVersionToLocal(ctx, ver.ID, "")
		if err != nil {
			return nil, fmt.Errorf("transparent recall failed for %s: %w", vp, err)
		}
		localFile = restored
	}

	f, err := os.Open(localFile)
	if err != nil {
		return nil, err
	}
	_ = v.store.UpdateAtime(ctx, node.ID, time.Now().UTC())
	return &vfsReadFile{
		file: f,
		info: &nodeFileInfo{
			name:    node.Name,
			size:    ver.Size,
			isDir:   false,
			modTime: node.Mtime,
			sha256:  ver.SHA256,
		},
	}, nil
}

func (v *VFS) RemoveAll(ctx context.Context, name string) error {
	if !v.canWrite {
		return os.ErrPermission
	}
	vp, err := v.resolvePath(name)
	if err != nil {
		return err
	}
	if vp == "/" {
		return os.ErrPermission
	}
	node, err := v.store.GetNodeByPath(ctx, vp)
	if err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			return os.ErrNotExist
		}
		return err
	}
	lp := v.localPath(meta.RelPath(vp))
	if err := os.RemoveAll(lp); err != nil && !os.IsNotExist(err) {
		return err
	}
	// Preserve historical versions on remote backends via soft-delete.
	if err := v.store.SoftDeleteNode(ctx, vp); err != nil {
		return err
	}
	action := "DELETE"
	if node.IsDir {
		action = "DELETE_DIR"
	}
	_ = v.store.AppendAuditLog(ctx, v.actor, action, vp, "soft-deleted locally; remote versions retained")
	return nil
}

func (v *VFS) Rename(ctx context.Context, oldName, newName string) error {
	if !v.canWrite {
		return os.ErrPermission
	}
	src, err := v.resolvePath(oldName)
	if err != nil {
		return err
	}
	dst, err := v.resolvePath(newName)
	if err != nil {
		return err
	}
	if src == dst {
		return nil
	}
	if _, err := v.store.GetNodeByPath(ctx, src); err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			return os.ErrNotExist
		}
		return err
	}

	srcLocal := v.localPath(meta.RelPath(src))
	dstLocal := v.localPath(meta.RelPath(dst))
	if _, err := os.Stat(srcLocal); err == nil {
		if err := os.MkdirAll(filepath.Dir(dstLocal), 0o755); err != nil {
			return err
		}
		if err := os.Rename(srcLocal, dstLocal); err != nil {
			return err
		}
	}
	if err := v.store.MoveNode(ctx, src, dst); err != nil {
		return err
	}
	_ = v.store.AppendAuditLog(ctx, v.actor, "MOVE", src, "to="+dst)
	return nil
}

type nodeFileInfo struct {
	name    string
	size    int64
	isDir   bool
	modTime time.Time
	sha256  string
}

func (n *nodeFileInfo) Name() string { return n.name }
func (n *nodeFileInfo) Size() int64  { return n.size }
func (n *nodeFileInfo) Mode() fs.FileMode {
	if n.isDir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (n *nodeFileInfo) ModTime() time.Time { return n.modTime }
func (n *nodeFileInfo) IsDir() bool        { return n.isDir }
func (n *nodeFileInfo) Sys() any           { return nil }

func (n *nodeFileInfo) ETag(ctx context.Context) (string, error) {
	if n.isDir {
		return fmt.Sprintf(`"%x"`, n.modTime.UnixNano()), nil
	}
	if n.sha256 != "" {
		short := n.sha256
		if len(short) > 16 {
			short = short[:16]
		}
		return `"` + short + `"`, nil
	}
	return fmt.Sprintf(`"%x-%x"`, n.modTime.UnixNano(), n.size), nil
}

func (n *nodeFileInfo) ContentType(ctx context.Context) (string, error) {
	if n.isDir {
		return "", nil
	}
	if ct := mime.TypeByExtension(path.Ext(n.name)); ct != "" {
		return ct, nil
	}
	return "application/octet-stream", nil
}

type vfsDir struct {
	ctx     context.Context
	vfs     *VFS
	node    *meta.Node
	vPath   string
	entries []fs.FileInfo
	loaded  bool
	offset  int
}

func (d *vfsDir) Close() error                       { return nil }
func (d *vfsDir) Read([]byte) (int, error)           { return 0, errors.New("is a directory") }
func (d *vfsDir) Write([]byte) (int, error)          { return 0, errors.New("is a directory") }
func (d *vfsDir) Seek(int64, int) (int64, error)     { return 0, errors.New("is a directory") }
func (d *vfsDir) Stat() (os.FileInfo, error)         { return d.vfs.nodeInfo(d.ctx, d.node) }

func (d *vfsDir) Readdir(count int) ([]fs.FileInfo, error) {
	if !d.loaded {
		children, err := d.vfs.store.ListChildren(d.ctx, d.vPath)
		if err != nil {
			return nil, err
		}
		d.entries = make([]fs.FileInfo, 0, len(children))
		for _, ch := range children {
			d.entries = append(d.entries, &nodeFileInfo{
				name:    ch.Name,
				size:    ch.Size,
				isDir:   ch.IsDir,
				modTime: ch.Mtime,
				sha256:  ch.SHA256,
			})
		}
		d.loaded = true
	}
	if d.offset >= len(d.entries) {
		if count > 0 {
			return nil, io.EOF
		}
		return nil, nil
	}
	if count <= 0 {
		out := d.entries[d.offset:]
		d.offset = len(d.entries)
		return out, nil
	}
	end := d.offset + count
	if end > len(d.entries) {
		end = len(d.entries)
	}
	out := d.entries[d.offset:end]
	d.offset = end
	return out, nil
}

type vfsReadFile struct {
	file *os.File
	info *nodeFileInfo
}

func (f *vfsReadFile) Close() error                         { return f.file.Close() }
func (f *vfsReadFile) Read(p []byte) (int, error)           { return f.file.Read(p) }
func (f *vfsReadFile) Write([]byte) (int, error)            { return 0, os.ErrPermission }
func (f *vfsReadFile) Seek(off int64, whence int) (int64, error) { return f.file.Seek(off, whence) }
func (f *vfsReadFile) Readdir(int) ([]fs.FileInfo, error)   { return nil, errors.New("not a directory") }
func (f *vfsReadFile) Stat() (os.FileInfo, error)           { return f.info, nil }

type vfsWriteFile struct {
	ctx     context.Context
	vfs     *VFS
	vPath   string
	tmpPath string
	file    *os.File
	closed  bool
}

func (f *vfsWriteFile) Read(p []byte) (int, error)                { return f.file.Read(p) }
func (f *vfsWriteFile) Write(p []byte) (int, error)               { return f.file.Write(p) }
func (f *vfsWriteFile) Seek(off int64, whence int) (int64, error) { return f.file.Seek(off, whence) }
func (f *vfsWriteFile) Readdir(int) ([]fs.FileInfo, error)        { return nil, errors.New("not a directory") }
func (f *vfsWriteFile) Stat() (os.FileInfo, error)                { return f.file.Stat() }

func (f *vfsWriteFile) Close() error {
	if f.closed {
		return nil
	}
	f.closed = true

	if _, err := f.file.Seek(0, io.SeekStart); err != nil {
		f.file.Close()
		_ = os.Remove(f.tmpPath)
		return err
	}
	h := sha256.New()
	size, err := io.Copy(h, f.file)
	if err != nil {
		f.file.Close()
		_ = os.Remove(f.tmpPath)
		return err
	}
	sumHex := hex.EncodeToString(h.Sum(nil))
	if err := f.file.Sync(); err != nil {
		f.file.Close()
		_ = os.Remove(f.tmpPath)
		return err
	}
	if err := f.file.Close(); err != nil {
		_ = os.Remove(f.tmpPath)
		return err
	}

	rel := meta.RelPath(f.vPath)
	dest := f.vfs.localPath(rel)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		_ = os.Remove(f.tmpPath)
		return err
	}
	if err := os.Rename(f.tmpPath, dest); err != nil {
		_ = os.Remove(f.tmpPath)
		return err
	}

	now := time.Now().UTC()
	if _, _, err := f.vfs.store.UpsertFileVersion(f.ctx, f.vPath, size, sumHex, rel, now); err != nil {
		return err
	}
	_ = f.vfs.store.AppendAuditLog(f.ctx, f.vfs.actor, "PUT", f.vPath, fmt.Sprintf("size=%d sha256=%s", size, sumHex[:12]))
	if f.vfs.engine != nil {
		f.vfs.engine.NotifyWrite(f.vPath)
	}
	return nil
}
