package pve

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type importCluster struct {
	s          *Service
	uploaded   map[string]string // the upload's fields; "file" is its bytes, "filename" its name
	order      []string
	uploadLen  int64
	rootAvail  int64
	cfg        url.Values
	created    url.Values
	deletedVM  bool
	deletedVol string
	template   bool
	size       int64
	deny       string
	failTask   string
	noFile     bool
	// onUploadPoll answers a poll of the task, true when it did.
	onUploadPoll     func(http.ResponseWriter) bool
	taskDone         bool
	deletedAfterTask bool
	onCreate         func()
	onRootCheck      func()
	take299          bool       // another VM takes the first selected ID
	locked299        bool       // another create holds 299's lock but has no config yet: nextid still returns 299
	left             bool       // the lowest free number is 299, whose cloud-init drive is on the storage already
	held299          bool       // VM 299 is there
	deleted299       url.Values // the parameters it was destroyed with
	name             string     // the name of the VM that was made
}

func newImportCluster(t *testing.T) *importCluster {
	ok, bad, left := "UPID:pve1:0:0:0:x:ok:u:", "UPID:pve1:0:0:0:x:bad:u:", "UPID:pve1:0:0:0:x:left:u:"
	b := &importCluster{size: 2 << 30, rootAvail: 90 << 30}
	task := func(w http.ResponseWriter, name string) {
		u := ok
		if b.failTask == name {
			u = bad
		}
		fmt.Fprintf(w, `{"data":%q}`, u)
	}
	t.Cleanup(leftNumbers.Clear)
	importSuffix = func() string { return "abc" }
	t.Cleanup(func() { importSuffix = func() string { return randBase36(8) } })
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/nodes/pve1/storage/imp/content/imp:import/pc-import-p1-abc.qcow2": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":{"size":%d}}`, b.size)
		},
		"DELETE /api2/json/nodes/pve1/storage/imp/content/import/pc-import-p1-abc.qcow2": func(w http.ResponseWriter, _ *http.Request) {
			if b.noFile {
				http.Error(w, "volume does not exist", http.StatusInternalServerError)
				return
			}
			b.deletedVol = "pc-import-p1-abc.qcow2"
			b.deletedAfterTask = b.taskDone
			task(w, "dropfile")
		},
		"POST /api2/json/nodes/pve1/storage/imp/upload": func(w http.ResponseWriter, r *http.Request) {
			if b.deny == "upload" {
				_, _ = io.Copy(io.Discard, r.Body) // or the server resets the connection and the client may see that first
				http.Error(w, "Permission check failed", http.StatusForbidden)
				return
			}
			b.uploadLen = r.ContentLength
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			b.uploaded = map[string]string{}
			for {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				data, _ := io.ReadAll(part)
				b.order = append(b.order, part.FormName())
				if part.FormName() == "filename" {
					b.uploaded["filename"], b.uploaded["file"] = part.FileName(), string(data)
				} else {
					b.uploaded[part.FormName()] = string(data)
				}
			}
			_, _ = io.Copy(io.Discard, r.Body) // to the stated length, as pveproxy does: a body cut short never gets an answer
			if b.failTask == "answer" {
				http.Error(w, "proxy error", http.StatusBadGateway)
				return
			}
			task(w, "upload")
		},
		"GET /api2/json/cluster/status": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"data":[{"type":"cluster","name":"lab"},{"type":"node","name":"pve3","local":0},{"type":"node","name":"pve2","local":1}]}`)
		},
		"GET /api2/json/nodes/pve2/status": func(w http.ResponseWriter, _ *http.Request) {
			if b.onRootCheck != nil {
				b.onRootCheck()
			}
			fmt.Fprintf(w, `{"data":{"rootfs":{"total":%d,"avail":%d}}}`, int64(100)<<30, b.rootAvail)
		},
		"GET /api2/json/cluster/options": say(`{"data":{"keyboard":"de"}}`),
		"GET /api2/json/cluster/nextid": func(w http.ResponseWriter, r *http.Request) {
			next := "300"
			if b.left || b.take299 && !b.held299 || b.locked299 {
				next = cmp.Or(r.URL.Query().Get("vmid"), "299")
			}
			if b.held299 && r.URL.Query().Get("vmid") == "299" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"errors":{"vmid":"VM 299 already exists"}}`)
				return
			}
			fmt.Fprintf(w, `{"data":%q}`, next)
		},
		"GET /api2/json/nodes/pve1/tasks/UPID:pve1:0:0:0:qmcreate-lock:299:u:/status": say(`{"data":{"status":"stopped","exitstatus":"can't lock file '/var/lock/qemu-server/lock-299.conf' - got timeout"}}`),
		"POST /api2/json/nodes/pve1/qemu/299/config":                                  func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"data":%q}`, left) },
		"GET /api2/json/nodes/pve1/tasks/" + left + "/status": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":{"status":"stopped","exitstatus":%q}}`, fmt.Sprintf(leftOn["zfs"], 299))
		},
		"DELETE /api2/json/nodes/pve1/qemu/299": func(w http.ResponseWriter, r *http.Request) {
			b.deleted299 = r.URL.Query()
			if b.failTask == "refuse" {
				http.Error(w, "can't lock file", http.StatusInternalServerError)
				return
			}
			b.held299 = b.failTask == "delete"
			task(w, "delete")
		},
		"GET /api2/json/nodes/pve1/qemu/299/config": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"data":{"name":%q}}`, b.name) },
		"GET /api2/json/nodes/pve1/qemu/300/config": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"data":{"name":%q}}`, b.name) },
		"GET /api2/json/cluster/resources": func(w http.ResponseWriter, _ *http.Request) {
			if b.held299 {
				fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":299,"node":"pve1"}]}`)
				return
			}
			fmt.Fprint(w, `{"data":[]}`)
		},
		"POST /api2/json/nodes/pve1/qemu": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			if b.locked299 && r.PostForm.Get("vmid") == "299" {
				fmt.Fprint(w, `{"data":"UPID:pve1:0:0:0:qmcreate-lock:299:u:"}`)
				return
			}
			if b.take299 && r.PostForm.Get("vmid") == "299" {
				b.held299 = true
				fmt.Fprint(w, `{"data":"UPID:pve1:0:0:0:qmcreate:299:u:"}`)
				return
			}
			b.created, b.name = r.PostForm, r.PostForm.Get("name")
			if !b.take299 {
				b.held299 = r.PostForm.Get("vmid") == "299"
			}
			if b.onCreate != nil {
				b.onCreate()
			}
			task(w, "create")
		},
		"POST /api2/json/nodes/pve1/qemu/300/config": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			if b.cfg == nil {
				b.cfg = r.PostForm
			}
			task(w, "config")
		},
		"POST /api2/json/nodes/pve1/qemu/300/template": func(w http.ResponseWriter, _ *http.Request) {
			b.template = true
			task(w, "template")
		},
		"POST /api2/json/nodes/pve1/qemu/300/status/stop": func(w http.ResponseWriter, _ *http.Request) { task(w, "stop") },
		"DELETE /api2/json/nodes/pve1/qemu/300": func(w http.ResponseWriter, _ *http.Request) {
			b.deletedVM = true
			task(w, "delete")
		},
		"GET /api2/json/nodes/pve1/tasks/" + ok + "/status": func(w http.ResponseWriter, _ *http.Request) {
			if b.onUploadPoll != nil && b.onUploadPoll(w) {
				return
			}
			fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
		},
		"GET /api2/json/nodes/pve1/tasks/UPID:pve1:0:0:0:qmcreate:299:u:/status": say(`{"data":{"status":"stopped","exitstatus":"VM 299 already exists"}}`),
		"GET /api2/json/nodes/pve1/tasks/" + bad + "/status": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"secret internal detail"}}`)
		},
	})
	b.s = &Service{C: c, ServiceID: "svc", PoolPrefix: "tp-"}
	return b
}

const imageBytes = "QFI\xfbnot really an image"

func goodImport() ImageImport {
	return ImageImport{Name: "golden", Source: strings.NewReader(imageBytes), SourceSize: int64(len(imageBytes)), Format: "qcow2", Checksum: "abc", ChecksumAlgorithm: "sha256",
		Node: "pve1", ImportStorage: "imp", DiskStorage: "local-zfs", HeadroomPct: 10}
}

func TestImportImage(t *testing.T) {
	b := newImportCluster(t)
	checked := int64(0)
	req := goodImport()
	req.CheckDisk = func(_ context.Context, size int64) error { checked = size; return nil }
	vmid, size, err := b.s.ImportImage(context.Background(), "p1", req)
	if err != nil || vmid != 300 || size != 2<<30 {
		t.Fatalf("%d %d %v", vmid, size, err)
	}
	// The bytes arrive here, so a node has no URL to fetch. fakePVE has no download-url route to call.
	if b.uploaded["content"] != "import" || b.uploaded["file"] != imageBytes || b.uploaded["checksum"] != "abc" || b.uploaded["checksum-algorithm"] != "sha256" {
		t.Fatalf("%v", b.uploaded)
	}
	if got := strings.Join(b.order, " "); got != "content checksum-algorithm checksum filename" {
		t.Fatalf("pveproxy's parser answers 400 to any other order: %s", got)
	}
	if b.uploadLen <= int64(len(imageBytes)) {
		t.Fatalf("PVE refuses an upload with no Content-Length: %d", b.uploadLen)
	}
	if checked != 2<<30 {
		t.Fatalf("the disk's virtual size goes to the check: %d", checked)
	}
	file := b.uploaded["filename"]
	if !strings.HasPrefix(file, "pc-import-p1-") || !strings.HasSuffix(file, ".qcow2") {
		t.Fatalf("the name comes from the portal, never the tenant: %q", file)
	}
	if b.created.Get("pool") != "tp-p1" || !importBuildRe.MatchString(b.created.Get("name")) {
		t.Fatalf("in the pool, and named so that no sample takes it for a server: %v", b.created)
	}
	if got := b.cfg.Get("scsi0"); got != "local-zfs:0,discard=on,import-from=imp:import/"+file {
		t.Fatalf("%q", got)
	}
	if b.cfg.Has("net0") {
		t.Fatalf("a template needs no NIC, and no SDN.Use: %v", b.cfg)
	}
	if !b.template || b.deletedVM || b.deletedVol == "" {
		t.Fatalf("converted, kept, file dropped: %+v", b)
	}
}

func TestImageImportTakesAFreshVMID(t *testing.T) {
	b := newImportCluster(t)
	b.take299 = true
	id, _, err := b.s.ImportImage(t.Context(), "p1", goodImport())
	if err != nil || id != 300 || !b.held299 || b.deleted299 != nil || b.deletedVM || !b.template {
		t.Fatalf("image %d: %v, foreign VM held %v, deleted %v, template %v", id, err, b.held299, b.deleted299, b.template)
	}
}

// A locked id with no config yet is still handed out by nextid; the import
// retries under the next free id instead of dispatching 299 again.
func TestImageImportSkipsLostIDWhenNextIDRepeats(t *testing.T) {
	shortCloneBackoff(t)
	b := newImportCluster(t)
	b.locked299 = true
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	id, _, err := b.s.ImportImage(ctx, "p1", goodImport())
	if err != nil || id != 300 || b.created.Get("vmid") != "300" || b.deleted299 != nil || b.deletedVM || !b.template {
		t.Fatalf("image %d: %v, created %v, deleted %v, template %v", id, err, b.created, b.deleted299, b.template)
	}
}

func TestImportImageFailures(t *testing.T) {
	ctx := context.Background()

	b := newImportCluster(t)
	b.deny = "upload"
	wantConflict(t, firstErr(b.s.ImportImage(ctx, "p1", goodImport())), "Datastore.AllocateTemplate")
	if b.created != nil || b.deletedVol != "" {
		t.Fatalf("a refused upload creates nothing: %+v", b)
	}

	// pveproxy spools to the API node's root disk first, so a big image must not fill it.
	b = newImportCluster(t)
	b.rootAvail = 11 << 30
	big := goodImport()
	big.SourceSize = 2 << 30
	wantConflict(t, firstErr(b.s.ImportImage(ctx, "p1", big)), "too large")
	if b.uploaded != nil {
		t.Fatalf("nothing may be sent: %v", b.uploaded)
	}

	// A source that ends short of its stated size must not pass for an upload.
	b = newImportCluster(t)
	short := goodImport()
	short.SourceSize += 10
	if err := firstErr(b.s.ImportImage(ctx, "p1", short)); err == nil || b.created != nil {
		t.Fatalf("%v %+v", err, b.created)
	}

	// The disk's size comes from the file: refused then, no VM, and the file goes.
	b = newImportCluster(t)
	refused := errors.New("over quota")
	overDisk := goodImport()
	overDisk.CheckDisk = func(context.Context, int64) error { return refused }
	if err := firstErr(b.s.ImportImage(ctx, "p1", overDisk)); !errors.Is(err, refused) || b.created != nil || b.deletedVol == "" {
		t.Fatalf("%v %+v", err, b)
	}

	b = newImportCluster(t)
	b.failTask = "upload"
	err := firstErr(b.s.ImportImage(ctx, "p1", goodImport()))
	wantConflict(t, err, "not a valid")
	if strings.Contains(err.Error(), "secret internal") || b.created != nil {
		t.Fatalf("the node's task log stays out of the message: %v", err)
	}

	b = newImportCluster(t)
	b.size = (MaxImportDiskGiB + 1) << 30
	wantConflict(t, firstErr(b.s.ImportImage(ctx, "p1", goodImport())), "limit")
	if b.created != nil || b.deletedVol == "" {
		t.Fatalf("too big: no VM, file gone: %+v", b)
	}

	b = newImportCluster(t)
	b.failTask = "config"
	err = firstErr(b.s.ImportImage(ctx, "p1", goodImport()))
	wantConflict(t, err, "could not be imported")
	if !b.deletedVM || b.deletedVol == "" || b.template {
		t.Fatalf("no VM and no file left: %+v", b)
	}

	// A cloud-init drive without a VM is no fault of the image: the import goes on under the next number, and that drive stays.
	b = newImportCluster(t)
	b.left = true
	if vmid, _, err := b.s.ImportImage(ctx, "p1", goodImport()); err != nil || vmid != 300 || !b.template || b.deletedVM {
		t.Fatalf("beside a left volume: VM %d, %v %+v", vmid, err, b)
	}
	if b.deleted299 == nil || b.deleted299.Has("destroy-unreferenced-disks") {
		t.Fatalf("the empty VM 299 was destroyed with %v, want it gone without the volume", b.deleted299)
	}
	// While VM 299 cannot be removed, nothing is made beside it, and its number is in the log: no sync shows it. The answer
	// does not blame the file.
	wait := LeftVolumeWait
	LeftVolumeWait = 0
	t.Cleanup(func() { LeftVolumeWait = wait })
	for _, fails := range []string{"refuse", "delete"} {
		logged := captureLog(t)
		b = newImportCluster(t)
		b.left, b.failTask = true, fails
		wantConflict(t, firstErr(b.s.ImportImage(ctx, "p1", goodImport())), "Your file is not the cause")
		if b.created.Get("vmid") != "299" || b.template || !strings.Contains(logged.String(), "vm 299 not confirmed destroyed") {
			t.Fatalf("%s: made %v, the log says:\n%s", fails, b.created, logged)
		}
	}

	b = newImportCluster(t)
	b.failTask = "template"
	if err := firstErr(b.s.ImportImage(ctx, "p1", goodImport())); err == nil || !b.deletedVM || b.deletedVol == "" {
		t.Fatalf("no VM and no file left: %v %+v", err, b)
	}
}

// The upload's task runs on the node whatever becomes of the call that started it. A cancelled call or a failed poll must
// not return before the task is over, or the file lands with the project's lock released and nothing to remove it.
func TestImportImageWaitsOutTheUploadTask(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := newImportCluster(t)
	polls := 0
	b.onUploadPoll = func(w http.ResponseWriter) bool {
		polls++
		switch polls {
		case 1:
			cancel() // the caller is gone
			http.Error(w, "proxy error", http.StatusBadGateway)
		case 2:
			http.Error(w, "proxy error", http.StatusBadGateway)
		case 3:
			fmt.Fprint(w, `{"data":{"status":"running"}}`)
		default:
			b.taskDone = true
			return false
		}
		return true
	}
	if err := firstErr(b.s.ImportImage(ctx, "p1", goodImport())); err == nil {
		t.Fatal("a cancelled import goes no further than the upload")
	}
	if !b.taskDone || b.deletedVol == "" || !b.deletedAfterTask {
		t.Fatalf("the file goes, and only after its task: done=%v deleted=%q after=%v", b.taskDone, b.deletedVol, b.deletedAfterTask)
	}
	if b.created != nil {
		t.Fatalf("no VM from a cancelled import: %v", b.created)
	}
}

// A refused upload keeps no file, so there is nothing to drop and no cause to report a file as left behind.
func TestRefusedUploadDropsNoFile(t *testing.T) {
	b := newImportCluster(t)
	b.failTask = "upload"
	b.noFile = true
	var logged bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(old)
	wantConflict(t, firstErr(b.s.ImportImage(context.Background(), "p1", goodImport())), "not a valid")
	if strings.Contains(logged.String(), "stays on the store") {
		t.Fatalf("%s", logged.String())
	}
}

// One upload at a time per provider, for as long as the body is on the API node's disk: not through the rest of the import.
func TestImportUploadLock(t *testing.T) {
	b := newImportCluster(t)
	held := map[string]bool{}
	var heldAtCreate bool
	b.s.ServiceID = "svc"
	b.s.FirewallLock = func(ctx context.Context, name string, _, wait time.Duration) (context.Context, func(), bool, error) {
		if held[name] {
			return nil, nil, false, nil
		}
		held[name] = true
		work, cancel := context.WithCancel(ctx)
		return work, func() { cancel(); held[name] = false }, true, nil
	}
	const lock = "pve-image-upload-svc"
	b.onCreate = func() { heldAtCreate = held[lock] }
	// Taken before the room check, or two could pass it.
	b.onRootCheck = func() {
		if !held[lock] {
			t.Error("the room check ran outside the lock")
		}
	}
	if err := firstErr(b.s.ImportImage(context.Background(), "p1", goodImport())); err != nil {
		t.Fatal(err)
	}
	if heldAtCreate || held[lock] {
		t.Fatalf("released once the body is off the node: at create %v, after %v", heldAtCreate, held[lock])
	}
	// A source that stops mid-body lets go of the lock at once, with no task to wait for and nothing to remove.
	b.deletedVol = ""
	failing := goodImport()
	failing.Source = io.MultiReader(strings.NewReader("QFI"), iotest.ErrReader(errors.New("source too slow")))
	if err := firstErr(b.s.ImportImage(context.Background(), "p1", failing)); err == nil || !strings.Contains(err.Error(), "source too slow") {
		t.Fatalf("the source's error comes back: %v", err)
	}
	if held[lock] || b.deletedVol != "" {
		t.Fatalf("lock held %v, dropped %q", held[lock], b.deletedVol)
	}
	// Another project's import while one uploads: refused with nothing sent.
	b = newImportCluster(t)
	b.s.ServiceID = "svc"
	b.s.FirewallLock = func(context.Context, string, time.Duration, time.Duration) (context.Context, func(), bool, error) {
		return nil, nil, false, nil
	}
	wantConflict(t, firstErr(b.s.ImportImage(context.Background(), "p2", goodImport())), "being uploaded on this provider")
	if b.uploaded != nil {
		t.Fatalf("%v", b.uploaded)
	}
}

func TestImportStopsWhenUploadLockIsLost(t *testing.T) {
	b := newImportCluster(t)
	b.s.FirewallLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
		work, cancel := context.WithCancel(ctx)
		b.onRootCheck = cancel
		return work, cancel, true, nil
	}
	if err := firstErr(b.s.ImportImage(t.Context(), "p1", goodImport())); !errors.Is(err, context.Canceled) || b.uploaded != nil {
		t.Fatalf("upload after lock loss: %v, %v", err, b.uploaded)
	}
}

func firstErr(_ int, _ int64, err error) error { return err }

// One import per project, also across API processes, by the short lease that a dead process loses.
func TestLockImageImport(t *testing.T) {
	_, c := fakePVE(t, nil)
	s := &Service{C: c}
	work, release, err := s.LockImageImport(t.Context(), "p1")
	if err != nil || work == nil {
		t.Fatal(err)
	}
	_, _, err = s.LockImageImport(t.Context(), "p1")
	wantConflict(t, err, "Another image import")
	if _, other, err := s.LockImageImport(t.Context(), "p2"); err != nil {
		t.Fatalf("another project: %v", err)
	} else {
		other()
	}
	release()
	s.FirewallLock = func(ctx context.Context, name string, lease, wait time.Duration) (context.Context, func(), bool, error) {
		if name != "pve-image-import-p1" || lease > time.Minute || wait != 0 {
			t.Fatalf("%s for %v, waits %v", name, lease, wait)
		}
		return ctx, func() {}, true, nil
	}
	if _, _, err := s.LockImageImport(t.Context(), "p1"); err != nil {
		t.Fatal(err)
	}
}

// The node has the whole file and its answer is lost: the file is removed all the same.
func TestImportDropsTheFileOfALostAnswer(t *testing.T) {
	b := newImportCluster(t)
	b.failTask = "answer"
	if err := firstErr(b.s.ImportImage(t.Context(), "p1", goodImport())); err == nil || b.created != nil || b.deletedVol == "" {
		t.Fatalf("%v, VM %v, dropped %q", err, b.created, b.deletedVol)
	}
}

// What a cut import left on the import store goes: in the sync once no import can use it, at the project's end at once,
// and there nil means that nothing is left.
func TestRemoveImportFiles(t *testing.T) {
	now := time.Now()
	old, young := now.Add(-staleImportFile-time.Minute).Unix(), now.Add(-staleImportFile+time.Minute).Unix()
	const mine, yours, longer = "pc-import-p1-abc.qcow2", "pc-import-p2-abc.qcow2", "pc-import-p1-x-abc.qcow2"
	for _, c := range []struct {
		name          string
		ended, shared bool
		ctime         int64
		down, denied  bool // node pve2; the delete
		absent, busy  bool // the store; an upload
		locked        bool
		deletes       int
		err           string
	}{
		{name: "sync, old", ctime: old, deletes: 2},
		{name: "sync, an import may use it", ctime: young},
		{name: "sync, no time", ctime: 0},
		{name: "sync, shared store", ctime: old, shared: true, deletes: 1},
		{name: "sync, a node is down", ctime: old, down: true, deletes: 1},
		{name: "sync, may not delete", ctime: old, denied: true, err: "Datastore.Allocate"},
		{name: "end", ended: true, ctime: young, deletes: 2},
		{name: "end, a node is down", ended: true, ctime: young, down: true, deletes: 1, err: "on node pve2 is not active"},
		{name: "end, shared store, a node is down", ended: true, shared: true, ctime: young, down: true, deletes: 1},
		{name: "end, may not delete", ended: true, ctime: young, denied: true, err: "Datastore.Allocate"},
		{name: "end, an upload runs", ended: true, ctime: young, busy: true, err: "an upload is running on node pve1"},
		{name: "end, an import runs", ended: true, ctime: young, locked: true, err: "Another image import"},
		{name: "end, the store is gone from Proxmox", ended: true, ctime: young, absent: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			deletes, shared := 0, 0
			if c.shared {
				shared = 1
			}
			routes := fakeRoutes{
				"GET /api2/json/nodes": say(`{"data":[{"node":"pve1","status":"online"},{"node":"pve2","status":"offline"}]}`),
				"GET /api2/json/storage": func(w http.ResponseWriter, _ *http.Request) {
					if c.absent {
						fmt.Fprint(w, `{"data":[]}`)
						return
					}
					fmt.Fprintf(w, `{"data":[{"storage":"imp","type":"dir","content":"import","shared":%d}]}`, shared)
				},
				"GET /api2/json/cluster/resources": func(w http.ResponseWriter, _ *http.Request) {
					second := "available"
					if c.down {
						second = "unknown"
					}
					fmt.Fprintf(w, `{"data":[{"type":"storage","storage":"imp","node":"pve1","status":"available"},{"type":"storage","storage":"imp","node":"pve2","status":%q}]}`, second)
				},
				"GET /api2/json/nodes/pve1/tasks": func(w http.ResponseWriter, _ *http.Request) {
					if c.busy {
						fmt.Fprint(w, `{"data":[{"node":"pve1","type":"imgcopy","starttime":1}]}`)
						return
					}
					fmt.Fprint(w, `{"data":[{"node":"pve1","type":"imgcopy","starttime":1,"endtime":2}]}`)
				},
			}
			for _, node := range []string{"pve1", "pve2"} {
				up := "UPID:" + node + ":0:0:0:imgdel:x:u:"
				base := "/api2/json/nodes/" + node
				routes["GET "+base+"/tasks/"+up+"/status"] = say(`{"data":{"status":"stopped","exitstatus":"OK"}}`)
				routes["GET "+base+"/storage/imp/content"] = func(w http.ResponseWriter, _ *http.Request) {
					var rows []string
					for _, f := range []string{mine, yours, longer, "customer.qcow2"} {
						rows = append(rows, fmt.Sprintf(`{"volid":"imp:import/%s","content":"import","ctime":%d,"size":1}`, f, c.ctime))
					}
					fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
				}
				// Any other file has no route, which fails the test.
				routes["DELETE "+base+"/storage/imp/content/import/"+mine] = func(w http.ResponseWriter, _ *http.Request) {
					if c.denied {
						http.Error(w, "Permission check failed", http.StatusForbidden)
						return
					}
					deletes++
					fmt.Fprintf(w, `{"data":%q}`, up)
				}
			}
			_, client := fakePVE(t, routes)
			s := &Service{C: client}
			if c.locked {
				_, release, err := s.LockImageImport(t.Context(), "p1")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			var err error
			if c.ended {
				err = s.RemoveImportFiles(t.Context(), "p1", "imp")
			} else {
				var files []ImportFile
				if files, err = s.ImportFiles(t.Context(), "imp"); err == nil {
					err = s.RemoveOldImportFiles(t.Context(), "p1", "imp", files)
				}
			}
			if deletes != c.deletes || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
				t.Fatalf("deleted %d, want %d: %v, want %q", deletes, c.deletes, err, c.err)
			}
		})
	}
}
