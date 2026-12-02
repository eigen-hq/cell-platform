// Command source moves sources and images between the cell's build Jobs
// and its registry (E-188). It runs from the platform image:
//
//	source htpasswd <file>          the registry's account file, from REGISTRY_PASSWORD
//	source pack <dir> <repo:tag>    a fetched checkout as a source artifact
//	source pull <repo@digest> <dir> a source artifact into a directory
//	source push <layout> <repo:tag> a built OCI layout as an image
//
// pack and push write what they made to the termination log, where the
// operator reads it. Everything they read came from a stranger: names stay
// inside their directory, sizes have caps, only files, directories and
// links within the tree pass.
package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/eigen-hq/eigen-platform/internal/oci"
)

const (
	maxArchive = 512 << 20 // a packed source
	maxFiles   = 50_000
	maxTree    = 2 << 30 // an unpacked source
	maxImage   = 4 << 30 // all blobs of a built image
	maxJSON    = 4 << 20
)

var termination = "/dev/termination-log"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "source:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: source htpasswd|pack|pull|push <args>")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	switch cmd, args := args[0], args[1:]; {
	case cmd == "htpasswd" && len(args) == 1:
		return htpasswd(args[0])
	case cmd == "pack" && (len(args) == 2 || len(args) == 3):
		return pack(ctx, registry(), args[0], args[1], strings.Join(args[2:], ""))
	case cmd == "pull" && len(args) == 2:
		return pull(ctx, registry(), args[0], args[1])
	case cmd == "push" && len(args) == 2:
		return push(ctx, registry(), args[0], args[1])
	default:
		return fmt.Errorf("unknown command or wrong arguments: %s %q", cmd, args)
	}
}

func registry() *oci.Registry {
	return &oci.Registry{URL: os.Getenv("REGISTRY_URL"), Password: os.Getenv("REGISTRY_PASSWORD")}
}

// htpasswd writes the registry's one account, the builder.
func htpasswd(path string) error {
	pw := os.Getenv("REGISTRY_PASSWORD")
	if len(pw) < 16 {
		return fmt.Errorf("REGISTRY_PASSWORD is not set or shorter than 16 characters")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte("builder:"+string(hash)+"\n"), 0o444)
}

// report writes what a command made where the operator reads it.
func report(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return os.WriteFile(termination, b, 0o644)
}

func splitTag(s string) (string, string, error) {
	repo, tag, ok := strings.Cut(s, ":")
	if !ok || repo == "" || tag == "" || strings.ContainsAny(tag, "/@") {
		return "", "", fmt.Errorf("%q is not repo:tag", s)
	}
	return repo, tag, nil
}

// pack stores dir, without .git, as a source artifact. A checkout names
// its commit in .git/HEAD; an upload that holds one folder alone is that
// folder, unless the app's folder a person named is there as given.
func pack(ctx context.Context, r *oci.Registry, dir, ref, keep string) error {
	repo, tag, err := splitTag(ref)
	if err != nil {
		return err
	}
	commit, err := headCommit(dir)
	if err != nil {
		return err
	}
	_, named := os.Lstat(filepath.Join(dir, keep))
	if entries, err := os.ReadDir(dir); commit == "" && (keep == "" || named != nil) && err == nil && len(entries) == 1 && entries[0].IsDir() {
		dir = filepath.Join(dir, entries[0].Name())
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeTar(dir, pw)) }()
	artifact, err := r.PushSource(ctx, repo, tag, oci.SourceType, oci.MediaTarGz, pr, maxArchive)
	_ = pr.CloseWithError(err)
	if err != nil {
		return err
	}
	return report(map[string]string{"commit": commit, "artifact": artifact})
}

// headCommit reads the commit a checkout names in .git/HEAD, inside dir
// only: "" for none.
func headCommit(dir string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	head, err := root.ReadFile(".git/HEAD")
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf(".git/HEAD: %w", err)
	}
	commit := strings.TrimSpace(string(head))
	if _, err := hex.DecodeString(commit); err != nil || (len(commit) != 40 && len(commit) != 64) {
		return "", errors.New("the checkout is not at a commit")
	}
	return commit, nil
}

// writeTar writes dir as tar+gzip: files, directories and symlinks, no
// owners or times, so the same tree packs the same.
func writeTar(dir string, w io.Writer) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	files := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if e.Name() == ".git" {
			if e.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if files++; files > maxFiles {
			return fmt.Errorf("more than %d files", maxFiles)
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		h := &tar.Header{Name: name, Mode: int64(info.Mode().Perm()), Format: tar.FormatPAX}
		switch {
		case info.Mode().IsRegular():
			h.Typeflag, h.Size = tar.TypeReg, info.Size()
		case info.IsDir():
			h.Typeflag, h.Name = tar.TypeDir, name+"/"
		case info.Mode()&fs.ModeSymlink != 0:
			if h.Linkname, err = root.Readlink(name); err != nil {
				return err
			}
			h.Typeflag = tar.TypeSymlink
		default:
			return nil
		}
		if err := tw.WriteHeader(h); err != nil || h.Typeflag != tar.TypeReg {
			return err
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		_, err = io.CopyN(tw, f, h.Size)
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// pull unpacks the source artifact ref names into dir.
func pull(ctx context.Context, r *oci.Registry, ref, dir string) error {
	body, d, err := r.Source(ctx, ref)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	t := &tree{root: root}
	if d.MediaType == oci.MediaZip {
		err = t.unzip(body, filepath.Join(filepath.Dir(filepath.Clean(dir)), ".upload.zip"))
	} else {
		err = t.untar(body)
	}
	if err != nil {
		return err
	}
	return links(dir)
}

// links checks every link of the tree in dir where it really points, as
// one link may lead through another: a link that ends outside the tree
// fails the pull, one that points nowhere is dropped.
func links(dir string) error {
	top, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	return filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.Type()&fs.ModeSymlink == 0 {
			return err
		}
		real, err := filepath.EvalSymlinks(p)
		if errors.Is(err, fs.ErrNotExist) {
			return os.Remove(p)
		}
		if err != nil {
			return err
		}
		if rel, err := filepath.Rel(top, real); err != nil || !filepath.IsLocal(rel) {
			name, _ := filepath.Rel(dir, p)
			return fmt.Errorf("the archive holds a link %q that leads outside", name)
		}
		return nil
	})
}

// untar unpacks a tar+gzip body into the tree.
func (t *tree) untar(body io.Reader) error {
	gz, err := gzip.NewReader(body)
	if err != nil {
		return fmt.Errorf("the archive is not gzip: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			// Read the blob to its end, where its digest is checked.
			_, err = io.Copy(io.Discard, body)
			return err
		}
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = t.dir(h.Name)
		case tar.TypeReg:
			err = t.file(h.Name, h.FileInfo().Mode(), tr)
		case tar.TypeSymlink:
			err = t.link(h.Name, h.Linkname)
		}
		if err != nil {
			return err
		}
	}
}

// tree writes entries into root and counts them against the caps.
type tree struct {
	root  *os.Root
	files int
	bytes int64
}

// clean says where name lands inside the tree, or fails for a name that
// leaves it.
func clean(name string) (string, error) {
	n := path.Clean(strings.ReplaceAll(name, `\`, "/"))
	if n == "." || !filepath.IsLocal(n) {
		return "", fmt.Errorf("the archive holds an unsafe path %q", name)
	}
	return n, nil
}

func (t *tree) count() error {
	if t.files++; t.files > maxFiles {
		return fmt.Errorf("the archive holds more than %d files", maxFiles)
	}
	return nil
}

func (t *tree) dir(name string) error {
	// tar -c . names the top folder "./".
	if path.Clean(strings.ReplaceAll(name, `\`, "/")) == "." {
		return nil
	}
	n, err := clean(name)
	if err != nil {
		return err
	}
	if err := t.count(); err != nil {
		return err
	}
	return t.root.MkdirAll(n, 0o755)
}

func (t *tree) file(name string, mode fs.FileMode, r io.Reader) error {
	n, err := clean(name)
	if err != nil {
		return err
	}
	if err := t.count(); err != nil {
		return err
	}
	if err := t.root.MkdirAll(path.Dir(n), 0o755); err != nil {
		return err
	}
	f, err := t.root.OpenFile(n, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644|mode.Perm()&0o111)
	if err != nil {
		return err
	}
	written, err := io.Copy(f, io.LimitReader(r, maxTree-t.bytes+1))
	t.bytes += written
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && t.bytes > maxTree {
		err = fmt.Errorf("the archive unpacks to more than %d bytes", maxTree)
	}
	return err
}

// link keeps a symlink that points inside the tree.
func (t *tree) link(name, target string) error {
	n, err := clean(name)
	if err != nil {
		return err
	}
	if path.IsAbs(target) || !filepath.IsLocal(path.Join(path.Dir(n), target)) {
		return fmt.Errorf("the archive holds a link %q that points outside: %q", name, target)
	}
	if err := t.count(); err != nil {
		return err
	}
	if err := t.root.MkdirAll(path.Dir(n), 0o755); err != nil {
		return err
	}
	return t.root.Symlink(target, n)
}

// unzip unpacks a zip upload; a zip is read from its end, so it lands in
// a file first.
func (t *tree) unzip(body io.Reader, tmp string) error {
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	defer func() { _ = f.Close() }()
	size, err := io.Copy(f, body)
	if err != nil {
		return err
	}
	z, err := zip.NewReader(f, size)
	if err != nil {
		return fmt.Errorf("the archive is not zip: %w", err)
	}
	for _, e := range z.File {
		if strings.HasPrefix(e.Name, "__MACOSX/") {
			continue
		}
		mode := e.Mode()
		switch {
		case mode.IsDir():
			err = t.dir(e.Name)
		case mode&fs.ModeSymlink != 0:
			err = t.zipLink(e)
		case mode.IsRegular():
			err = t.zipFile(e)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (t *tree) zipFile(e *zip.File) error {
	r, err := e.Open()
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	return t.file(e.Name, e.Mode(), r)
}

func (t *tree) zipLink(e *zip.File) error {
	r, err := e.Open()
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	target, err := io.ReadAll(io.LimitReader(r, 4096))
	if err != nil {
		return err
	}
	return t.link(e.Name, string(target))
}

// push stores the image BuildKit wrote as an OCI layout under repo:tag:
// every manifest, config and layer the index names, each read from the
// layout's blobs and checked against its digest.
func push(ctx context.Context, r *oci.Registry, layout, ref string) error {
	repo, tag, err := splitTag(ref)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(layout)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	idx, err := readJSON(root, "index.json", maxJSON)
	if err != nil {
		return err
	}
	var index oci.Manifest
	if err := json.Unmarshal(idx, &index); err != nil {
		return fmt.Errorf("index.json: %w", err)
	}
	if len(index.Manifests) != 1 {
		return fmt.Errorf("the build wrote %d images, not one", len(index.Manifests))
	}
	p := &pusher{r: r, repo: repo, root: root}
	digest, err := p.manifest(ctx, index.Manifests[0], tag)
	if err != nil {
		return err
	}
	slices.Sort(p.platforms)
	slices.Sort(p.ports)
	return report(map[string]any{"digest": digest, "platforms": slices.Compact(p.platforms), "ports": slices.Compact(p.ports)})
}

type pusher struct {
	r         *oci.Registry
	repo      string
	root      *os.Root
	total     int64
	platforms []string
	ports     []int32
}

func blobPath(digest string) (string, error) {
	h, ok := strings.CutPrefix(digest, "sha256:")
	if _, err := hex.DecodeString(h); !ok || len(h) != 64 || err != nil || h != strings.ToLower(h) {
		return "", fmt.Errorf("digest %q is not sha256:<64 hex>", digest)
	}
	return "blobs/sha256/" + h, nil
}

func readJSON(root *os.Root, name string, max int64) ([]byte, error) {
	f, err := regular(root, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(b)) > max {
		err = fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	return b, err
}

func regular(root *os.Root, name string) (*os.File, error) {
	if info, err := root.Lstat(name); err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("%s is not a file in the layout", name), err)
	}
	return root.Open(name)
}

// manifest pushes a manifest or index with all it names, then itself under
// ref, and returns its digest.
func (p *pusher) manifest(ctx context.Context, d oci.Descriptor, ref string) (string, error) {
	name, err := blobPath(d.Digest)
	if err != nil {
		return "", err
	}
	body, err := readJSON(p.root, name, maxJSON)
	if err != nil {
		return "", err
	}
	if oci.Digest(body) != d.Digest {
		return "", fmt.Errorf("manifest %s does not match its digest", d.Digest)
	}
	var m oci.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return "", fmt.Errorf("manifest %s: %w", d.Digest, err)
	}
	media := m.MediaType
	if media == "" {
		media = d.MediaType
	}
	switch media {
	case oci.MediaIndex:
		for _, c := range m.Manifests {
			if _, err := p.manifest(ctx, c, c.Digest); err != nil {
				return "", err
			}
		}
	case oci.MediaImage:
		if m.Config == nil {
			return "", fmt.Errorf("manifest %s has no config", d.Digest)
		}
		if err := p.config(ctx, *m.Config); err != nil {
			return "", err
		}
		for _, l := range m.Layers {
			if err := p.blob(ctx, l); err != nil {
				return "", err
			}
		}
	default:
		return "", fmt.Errorf("manifest %s is %q", d.Digest, media)
	}
	return p.r.PushManifest(ctx, p.repo, ref, media, body)
}

// config pushes an image config and notes its platform and ports.
func (p *pusher) config(ctx context.Context, d oci.Descriptor) error {
	if err := p.blob(ctx, d); err != nil {
		return err
	}
	name, _ := blobPath(d.Digest)
	b, err := readJSON(p.root, name, maxJSON)
	if err != nil {
		return err
	}
	var cfg struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Config       struct {
			ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		} `json:"config"`
	}
	if json.Unmarshal(b, &cfg) != nil || cfg.OS == "" || cfg.OS == "unknown" {
		// An attestation, not an image: nothing to note.
		return nil
	}
	p.platforms = append(p.platforms, cfg.OS+"/"+cfg.Architecture)
	p.ports = append(p.ports, oci.TCPPorts(cfg.Config.ExposedPorts)...)
	return nil
}

func (p *pusher) blob(ctx context.Context, d oci.Descriptor) error {
	name, err := blobPath(d.Digest)
	if err != nil {
		return err
	}
	if p.total += d.Size; d.Size < 0 || p.total > maxImage {
		return fmt.Errorf("the image is larger than %d bytes", maxImage)
	}
	if ok, err := p.r.HasBlob(ctx, p.repo, d.Digest); err != nil || ok {
		return err
	}
	f, err := regular(p.root, name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	got, err := p.r.PushBlob(ctx, p.repo, d.MediaType, f, d.Size)
	if err == nil && (got.Digest != d.Digest || got.Size != d.Size) {
		err = fmt.Errorf("blob %s does not match its digest", d.Digest)
	}
	return err
}
