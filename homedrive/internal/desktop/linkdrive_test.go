package desktop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// linkDrive is an in-memory fs.Fs that behaves like rclone's Drive backend
// with export_formats=link.html (never Google, see homedrive-test-mocks):
//   - a Google file named N is listed and found as "N.link.html", an object of
//     MIME type application/x-link-html whose content is the HTML redirect and
//     whose size is that content's length; it refuses Update;
//   - an ordinary file is listed and found under its own name;
//   - Move of a link object needs a destination that ends in ".link.html" and
//     renames the Google file to the stem;
//   - Remove sends the file to the trash (the trashed list).
type linkDrive struct {
	mu      sync.Mutex
	items   map[string]*linkItem // by ID
	next    int
	trashed []string // names of removed files
	calls   []string
}

type linkItem struct {
	id, name string // name is the Drive path of the file, without ".link.html"
	google   string // Google type ("document", "spreadsheet", ...), "" for an ordinary file
	data     string
	mtime    time.Time
}

var linkTestTime = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// googleURL is the webViewLink Drive gives each type.
var googleURL = map[string]string{
	"document":     "https://docs.google.com/document/d/%s/edit?usp=drivesdk",
	"spreadsheet":  "https://docs.google.com/spreadsheets/d/%s/edit?usp=drivesdk",
	"presentation": "https://docs.google.com/presentation/d/%s/edit?usp=drivesdk",
	"drawing":      "https://docs.google.com/drawings/d/%s/edit?usp=drivesdk",
	"form":         "https://docs.google.com/forms/d/%s/edit?usp=drivesdk",
	"site":         "https://sites.google.com/d/%s/edit",
	"map":          "https://www.google.com/maps/d/edit?mid=%s&usp=drivesdk",
	"script":       "https://script.google.com/d/%s/edit?usp=drivesdk",
}

func newLinkDrive() *linkDrive { return &linkDrive{items: map[string]*linkItem{}} }

// addGoogle adds a Google file of the given type and returns its ID.
func (d *linkDrive) addGoogle(name, typ string) string { return d.add(name, typ, "") }

// addFile adds an ordinary file and returns its ID.
func (d *linkDrive) addFile(name, data string) string { return d.add(name, "", data) }

func (d *linkDrive) add(name, google, data string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next++
	it := &linkItem{id: fmt.Sprintf("id%03d", d.next), name: name, google: google, data: data, mtime: linkTestTime}
	d.items[it.id] = it
	return it.id
}

func (d *linkDrive) html(it *linkItem) string {
	u := fmt.Sprintf(googleURL[it.google], it.id)
	_, base := splitDir(it.name)
	return fmt.Sprintf("<html>\n<head>\n  <meta http-equiv=\"refresh\" content=\"0; url=%s\" />\n  <title>%s</title>\n</head>\n</html>\n", u, base)
}

func (d *linkDrive) object(it *linkItem) *linkDriveObject {
	if it.google == "" {
		return &linkDriveObject{d: d, id: it.id, remote: it.name, mime: "text/plain", data: it.data, mtime: it.mtime}
	}
	return &linkDriveObject{d: d, id: it.id, remote: it.name + linkExt, mime: linkMime, data: d.html(it), mtime: it.mtime, link: true}
}

// find returns the item a Drive name stands for: an ordinary file by its name
// or a Google file by "<name>.link.html". Lock held.
func (d *linkDrive) find(remote string) *linkItem {
	var found *linkItem
	for _, it := range d.items {
		match := it.google == "" && it.name == remote || it.google != "" && it.name+linkExt == remote
		if match && (found == nil || it.id < found.id) {
			found = it
		}
	}
	return found
}

func (d *linkDrive) log(op, path string) {
	d.mu.Lock()
	d.calls = append(d.calls, op+" "+path)
	d.mu.Unlock()
}

func (d *linkDrive) Name() string             { return "linkdrive" }
func (d *linkDrive) Root() string             { return "" }
func (d *linkDrive) String() string           { return "link drive" }
func (d *linkDrive) Precision() time.Duration { return time.Millisecond }
func (d *linkDrive) Hashes() hash.Set         { return hash.NewHashSet(hash.MD5) }
func (d *linkDrive) Features() *rclonefs.Features {
	return (&rclonefs.Features{CanHaveEmptyDirectories: true, DuplicateFiles: true}).Fill(context.Background(), d)
}

func (d *linkDrive) List(_ context.Context, dir string) (rclonefs.DirEntries, error) {
	d.log("List", dir)
	d.mu.Lock()
	defer d.mu.Unlock()
	ids := make([]string, 0, len(d.items))
	for id := range d.items {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out rclonefs.DirEntries
	for _, id := range ids {
		if parent, base := splitDir(d.items[id].name); parent == dir && base != "" {
			out = append(out, d.object(d.items[id]))
		}
	}
	return out, nil
}

func (d *linkDrive) NewObject(_ context.Context, remote string) (rclonefs.Object, error) {
	d.log("NewObject", remote)
	d.mu.Lock()
	defer d.mu.Unlock()
	it := d.find(remote)
	if it == nil {
		return nil, rclonefs.ErrorObjectNotFound
	}
	return d.object(it), nil
}

func (d *linkDrive) Put(_ context.Context, in io.Reader, src rclonefs.ObjectInfo, _ ...rclonefs.OpenOption) (rclonefs.Object, error) {
	d.log("Put", src.Remote())
	b, err := io.ReadAll(in)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next++
	it := &linkItem{id: fmt.Sprintf("id%03d", d.next), name: src.Remote(), data: string(b), mtime: linkTestTime}
	d.items[it.id] = it
	return d.object(it), nil
}

func (d *linkDrive) Mkdir(context.Context, string) error { return nil }
func (d *linkDrive) Rmdir(context.Context, string) error { return nil }

// Move acts by ID, like Drive. A link object needs a ".link.html" destination
// (backend/drive: "Can't move - not same document type").
func (d *linkDrive) Move(_ context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	so, ok := src.(*linkDriveObject)
	if !ok {
		return nil, rclonefs.ErrorCantMove
	}
	d.log("Move", so.remote+" -> "+remote)
	d.mu.Lock()
	defer d.mu.Unlock()
	it := d.items[so.id]
	if it == nil {
		return nil, rclonefs.ErrorObjectNotFound
	}
	if so.link {
		if !strings.HasSuffix(remote, linkExt) {
			return nil, rclonefs.ErrorCantMove
		}
		remote = strings.TrimSuffix(remote, linkExt)
	}
	it.name = remote
	return d.object(it), nil
}

func (d *linkDrive) Copy(_ context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	d.log("Copy", src.Remote()+" -> "+remote)
	return nil, errors.New("link drive: Copy is not expected")
}

type linkDriveObject struct {
	d      *linkDrive
	id     string
	remote string
	mime   string
	data   string
	mtime  time.Time
	link   bool
}

func (o *linkDriveObject) Fs() rclonefs.Info                 { return o.d }
func (o *linkDriveObject) String() string                    { return o.remote }
func (o *linkDriveObject) Remote() string                    { return o.remote }
func (o *linkDriveObject) Storable() bool                    { return true }
func (o *linkDriveObject) ID() string                        { return o.id }
func (o *linkDriveObject) MimeType(context.Context) string   { return o.mime }
func (o *linkDriveObject) Size() int64                       { return int64(len(o.data)) }
func (o *linkDriveObject) ModTime(context.Context) time.Time { return o.mtime }
func (o *linkDriveObject) SetModTime(context.Context, time.Time) error {
	o.d.log("SetModTime", o.remote)
	return nil
}
func (o *linkDriveObject) Hash(context.Context, hash.Type) (string, error) { return "", nil }

func (o *linkDriveObject) Open(context.Context, ...rclonefs.OpenOption) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader([]byte(o.data))), nil
}

func (o *linkDriveObject) Update(context.Context, io.Reader, rclonefs.ObjectInfo, ...rclonefs.OpenOption) error {
	o.d.log("Update", o.remote)
	if o.link {
		return errors.New("cannot update link files")
	}
	return nil
}

func (o *linkDriveObject) Remove(context.Context) error {
	o.d.log("Remove", o.remote)
	o.d.mu.Lock()
	defer o.d.mu.Unlock()
	it := o.d.items[o.id]
	if it == nil {
		return rclonefs.ErrorObjectNotFound
	}
	o.d.trashed = append(o.d.trashed, it.name)
	delete(o.d.items, o.id)
	return nil
}
