package sim_test

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/serve"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

func rawPost(t *testing.T, url, body string) (int, []byte, http.Header) {
	t.Helper()
	r, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	r.Header.Set("Content-Type", "text/xml; charset=utf-8")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, res.Header
}

const samlHeader = `<soapenv:Header><Security xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"><saml2:Assertion xmlns:saml2="urn:oasis:names:tc:SAML:2.0:assertion" ID="_x"><saml2:Subject><saml2:NameID>intruder@example.invalid</saml2:NameID></saml2:Subject></saml2:Assertion></Security></soapenv:Header>`

// Every spelling of the passwordless logins is refused, on the API handler
// and on vcsim's own loopback listener, with or without an account set up.
func TestPasswordlessLoginsRefused(t *testing.T) {
	envelope := func(ns, body string) string {
		return `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"` + ns + `>` + samlHeader + `<soapenv:Body>` + body + `</soapenv:Body></soapenv:Envelope>`
	}
	this := `<_this xmlns="urn:vim25" type="SessionManager">SessionManager</_this>`
	requests := map[string]string{
		"dotted prefix":         envelope(` xmlns:v.x="urn:vim25"`, `<v.x:LoginByToken>`+this+`</v.x:LoginByToken>`),
		"hyphen prefix":         envelope(` xmlns:v-x="urn:vim25"`, `<v-x:LoginByToken>`+this+`</v-x:LoginByToken>`),
		"odd prefix":            envelope(` xmlns:_.-9="urn:vim25"`, `<_.-9:LoginByToken>`+this+`</_.-9:LoginByToken>`),
		"plain prefix":          envelope(` xmlns:vim25="urn:vim25"`, `<vim25:LoginByToken>`+this+`</vim25:LoginByToken>`),
		"default namespace":     envelope(``, `<LoginByToken xmlns="urn:vim25">`+this+`</LoginByToken>`),
		"mixed case":            envelope(``, `<loginByToken xmlns="urn:vim25">`+this+`</loginByToken>`),
		"upper case":            envelope(``, `<LOGINBYTOKEN xmlns="urn:vim25">`+this+`</LOGINBYTOKEN>`),
		"extension certificate": envelope(` xmlns:a.b="urn:vim25"`, `<a.b:LoginExtensionByCertificate>`+this+`<extensionKey>com.example</extensionKey></a.b:LoginExtensionByCertificate>`),
		"extension name":        envelope(``, `<LoginExtensionBySubjectName xmlns="urn:vim25">`+this+`<extensionKey>com.example</extensionKey></LoginExtensionBySubjectName>`),
		"sspi":                  envelope(``, `<LoginBySSPI xmlns="urn:vim25">`+this+`<base64Token>AAAA</base64Token></LoginBySSPI>`),
		"impersonate":           envelope(``, `<ImpersonateUser xmlns="urn:vim25">`+this+`<userName>administrator@vsphere.local</userName></ImpersonateUser>`),
	}
	for name, opts := range map[string]sim.Options{
		"with an account": {Credentials: map[string]string{"u": "p"}},
		"no account yet":  {Authenticate: func(string, string) bool { return false }},
		"open test mode":  {},
	} {
		t.Run(name, func(t *testing.T) {
			e := startWith(t, topology.Phase1("deny"), opts)
			for listener, base := range map[string]string{"API listener": e.srv.URL, "vcsim loopback": sim.InternalURL(e.sim)} {
				for spelling, req := range requests {
					status, body, header := rawPost(t, base+"/sdk", req)
					if status == http.StatusOK || bytes.Contains(body, []byte("Response>")) || bytes.Contains(body, []byte("intruder")) || !bytes.Contains(body, []byte("Fault")) {
						t.Errorf("%s, %s: a passwordless login was not refused: %d %s", listener, spelling, status, body)
					}
					for _, c := range (&http.Response{Header: header}).Cookies() {
						if c.Value != "" && e.sim.SessionUser(&http.Request{Header: http.Header{"Cookie": {c.String()}}}) != "" {
							t.Errorf("%s, %s: a session was created", listener, spelling)
						}
					}
				}
			}
			if name == "with an account" {
				if err := e.login("u", "p"); err != nil {
					t.Fatalf("a password login still works: %v", err)
				}
			}
		})
	}
}

// outside builds a datastore path that tries to climb from the datastore
// to dir.
func outside(ds, dir string) string {
	return "[" + ds + "] a/" + strings.Repeat("../", 40) + strings.TrimPrefix(filepath.ToSlash(dir), "/")
}

func listFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && p != dir {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// A datastore path with .. cannot read, write or delete outside the
// datastore, whichever call carries it, and nothing lands in the working
// directory. Searching a generated datastore answers as before.
func TestDatastorePathStaysInsideDatastore(t *testing.T) {
	canary := t.TempDir()
	if err := os.WriteFile(filepath.Join(canary, "secret.txt"), []byte("canary"), 0o600); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	before := listFiles(t, wd)

	e := startWith(t, topology.Phase1("dotdot"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f := find.NewFinder(e.client, true)
	dc, err := f.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.SetDatacenter(dc)
	dss, err := f.DatastoreList(ctx, "*")
	if err != nil || len(dss) == 0 {
		t.Fatalf("datastores: %v", err)
	}
	fm := object.NewFileManager(e.client)
	for _, ds := range dss {
		name := ds.Name()
		// read: copy out
		task, err := fm.CopyDatastoreFile(ctx, outside(name, canary)+"/secret.txt", dc, "["+name+"] a/copied.txt", dc, true)
		if err == nil {
			err = task.Wait(ctx)
		}
		if err == nil || !fault.Is(err, &types.NotSupported{}) {
			t.Errorf("%s: CopyDatastoreFile from outside: %v", name, err)
		}
		// write: copy in
		task, err = fm.CopyDatastoreFile(ctx, "["+name+"] a/seed.txt", dc, outside(name, canary)+"/planted.txt", dc, true)
		if err == nil {
			err = task.Wait(ctx)
		}
		if err == nil {
			t.Errorf("%s: CopyDatastoreFile to outside was accepted", name)
		}
		// delete
		task, err = fm.DeleteDatastoreFile(ctx, outside(name, canary), dc)
		if err == nil {
			err = task.Wait(ctx)
		}
		if err == nil {
			t.Errorf("%s: DeleteDatastoreFile outside was accepted", name)
		}
		if err := fm.MakeDirectory(ctx, outside(name, canary)+"/made", dc, true); err == nil {
			t.Errorf("%s: MakeDirectory outside was accepted", name)
		}

		// a VM whose files are named outside is created inside, if at all
		folders, _ := dc.Folders(ctx)
		pool, _ := f.DefaultResourcePool(ctx)
		spec := types.VirtualMachineConfigSpec{Name: "dotdot-" + name, GuestId: "otherGuest", Files: &types.VirtualMachineFileInfo{VmPathName: outside(name, canary) + "/planted.vmx"}}
		if task, err := folders.VmFolder.CreateVM(ctx, spec, pool, nil); err == nil {
			_ = task.Wait(ctx)
		}

		// searching the datastore root answers as it did before, and a
		// search named outside does not list outside
		browser, err := ds.Browser(ctx)
		if err != nil {
			t.Fatal(err)
		}
		task, err = browser.SearchDatastore(ctx, ds.Path(""), &types.HostDatastoreBrowserSearchSpec{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := task.WaitForResult(ctx, nil); err == nil || !fault.Is(err, &types.FileNotFound{}) {
			t.Errorf("%s: SearchDatastore of the root: %v, want FileNotFound as before", name, err)
		}
		for _, sub := range []bool{false, true} {
			spec := &types.HostDatastoreBrowserSearchSpec{MatchPattern: []string{"*"}}
			if sub {
				task, err = browser.SearchDatastoreSubFolders(ctx, outside(name, canary), spec)
			} else {
				task, err = browser.SearchDatastore(ctx, outside(name, canary), spec)
			}
			if err != nil {
				continue
			}
			info, err := task.WaitForResult(ctx, nil)
			if err == nil && strings.Contains(strings.ToLower(fmtValue(info.Result)), "secret.txt") {
				t.Errorf("%s: SearchDatastore listed a file outside the datastore", name)
			}
		}
	}
	if got := listFiles(t, canary); len(got) != 1 || filepath.Base(got[0]) != "secret.txt" {
		t.Fatalf("the directory outside changed: %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(canary, "secret.txt")); string(b) != "canary" {
		t.Fatalf("the file outside changed: %q", b)
	}
	if after := listFiles(t, wd); len(after) != len(before) {
		t.Fatalf("files appeared in the working directory: %d before, %d after", len(before), len(after))
	}
	// whatever vcsim wrote is under the instance's temporary directory
	if got := listFiles(t, sim.Home(e.sim)); len(got) == 0 {
		t.Log("no datastore files written")
	}
}

func fmtValue(v any) string {
	var b strings.Builder
	switch r := v.(type) {
	case types.HostDatastoreBrowserSearchResults:
		for _, f := range r.File {
			b.WriteString(f.GetFileInfo().Path + " ")
		}
	case types.ArrayOfHostDatastoreBrowserSearchResults:
		for _, s := range r.HostDatastoreBrowserSearchResults {
			b.WriteString(s.FolderPath + " ")
			for _, f := range s.File {
				b.WriteString(f.GetFileInfo().Path + " ")
			}
		}
	}
	return b.String()
}

// vcsim's file, NFC, guest file and /about routes, and any unknown path,
// are not found without a session: on the listener, on the API handler and
// on vcsim's own loopback listener. Nothing is written.
func TestUnservedPathsAreNotFound(t *testing.T) {
	e := startWith(t, topology.Phase1("paths"), sim.Options{Credentials: map[string]string{"u": "p"}})
	guarded := httptest.NewServer(serve.Guard(e.sim.Handler))
	t.Cleanup(guarded.Close)
	dsName := "cluster-01-vsanDatastore"
	paths := []string{
		"/folder/audit/unauth.txt?dcPath=dc-01&dsName=" + dsName,
		"/folder/unauth.txt?dsName=" + dsName,
		"/nfc/x/disk-0.vmdk",
		"/guestFile?id=1&token=x",
		"/about",
		"/unknown",
		"/sdkx",
		"/sdk/../folder/unauth.txt?dsName=" + dsName,
		"/sdk/%2e%2e/folder/unauth.txt?dsName=" + dsName,
		"//folder/unauth.txt?dsName=" + dsName,
	}
	for listener, base := range map[string]string{"listener": guarded.URL, "API handler": e.srv.URL, "vcsim loopback": sim.InternalURL(e.sim)} {
		for _, p := range paths {
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost} {
				r, _ := http.NewRequest(method, base+p, strings.NewReader("written"))
				client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
				res, err := client.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if listener == "vcsim loopback" && p == "/unknown" && res.StatusCode == http.StatusNotFound {
					continue
				}
				// vcsim's own mux redirects a path not in clean form to its
				// clean form, which is then not found
				redirect := res.StatusCode >= 300 && res.StatusCode < 400 && listener == "vcsim loopback"
				if res.StatusCode != http.StatusNotFound && !redirect {
					t.Errorf("%s: %s %s: %d %s, want 404", listener, method, p, res.StatusCode, body)
				}
			}
		}
	}
	for _, f := range listFiles(t, sim.Home(e.sim)) {
		if strings.Contains(f, "unauth") {
			t.Fatalf("an unauthenticated upload was written: %s", f)
		}
	}
	wd, _ := os.Getwd()
	if _, err := os.Stat(filepath.Join(wd, "ds:")); err == nil {
		t.Fatal("a ds: directory appeared in the working directory")
	}
	// the redirect targets are not found either
	for _, p := range []string{"/folder/unauth.txt?dsName=" + dsName} {
		res, err := http.Get(sim.InternalURL(e.sim) + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("vcsim loopback: GET %s: %d, want 404", p, res.StatusCode)
		}
	}
	// what clients use is still served
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/sdk/vimServiceVersions.xml", 200},
		{"GET", "/sdk/vimService.wsdl", 200},
		{"GET", "/vsanHealth/vsanServiceVersions.xml", 200},
		{"GET", "/", 200},
		{"POST", "/api/session", 401},
		{"POST", "/rest/com/vmware/cis/session", 401},
	} {
		r, _ := http.NewRequest(c.method, guarded.URL+c.path, nil)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s %s through the listener: %d, want %d", c.method, c.path, res.StatusCode, c.want)
		}
	}
	u := e.srv.URL
	e.srv.URL = guarded.URL
	if err := e.login("u", "p"); err != nil {
		t.Fatalf("a SOAP login through the listener: %v", err)
	}
	e.srv.URL = u
}

// A client cannot give a VM or host a RUN. or guestinfo. option, and
// powering on a VM that has RUN.container never runs a container command,
// even when the option got there without passing the dispatch hook.
func TestRunOptionsNeverReachAShell(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	stub := "#!/bin/sh\necho \"$0 $*\" >> " + calls + "\necho 0123456789ab\n"
	for _, name := range []string{"docker", "podman"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	injected := filepath.Join(bin, "INJECTED")

	e := startWith(t, topology.Phase1("runopt"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f := find.NewFinder(e.client, true)
	dc, err := f.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.SetDatacenter(dc)
	vms, err := f.VirtualMachineList(ctx, "*")
	if err != nil || len(vms) == 0 {
		t.Fatalf("VMs: %v", err)
	}
	vm := vms[0]
	value := "img; touch " + injected + "; #"
	for _, opts := range [][]types.BaseOptionValue{
		{&types.OptionValue{Key: "RUN.container", Value: value}, &types.OptionValue{Key: "RUN.mountdmi", Value: "false"}},
		{&types.OptionValue{Key: "run.Container", Value: value}},
		{&types.OptionValue{Key: " RUN.container", Value: value}},
		{&types.OptionValue{Key: "RUN.env.X", Value: "y"}},
		{&types.OptionValue{Key: "guestinfo.userdata", Value: "x"}},
	} {
		task, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{ExtraConfig: opts})
		if err == nil {
			err = task.Wait(ctx)
		}
		if err == nil || !fault.Is(err, &types.InvalidArgument{}) {
			t.Errorf("ReconfigVM with %q: %v, want InvalidArgument", opts[0].GetOptionValue().Key, err)
		}
	}
	folders, _ := dc.Folders(ctx)
	pool, _ := f.DefaultResourcePool(ctx)
	spec := types.VirtualMachineConfigSpec{Name: "runopt", GuestId: "otherGuest", Files: &types.VirtualMachineFileInfo{VmPathName: "[cluster-01-vsanDatastore]"}, ExtraConfig: []types.BaseOptionValue{&types.OptionValue{Key: "RUN.container", Value: value}}}
	if _, err := folders.VmFolder.CreateVM(ctx, spec, pool, nil); err == nil || !fault.Is(err, &types.InvalidArgument{}) {
		t.Errorf("CreateVM with RUN.container: %v, want InvalidArgument", err)
	}
	if _, err := vm.Clone(ctx, folders.VmFolder, "runopt-clone", types.VirtualMachineCloneSpec{Config: &spec}); err == nil || !fault.Is(err, &types.InvalidArgument{}) {
		t.Errorf("CloneVM with RUN.container: %v, want InvalidArgument", err)
	}
	hosts, err := f.HostSystemList(ctx, "*")
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := hosts[0].ConfigManager().OptionManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := advanced.Update(ctx, []types.BaseOptionValue{&types.OptionValue{Key: "RUN.container", Value: value}}); err == nil || !fault.Is(err, &types.InvalidArgument{}) {
		t.Errorf("host advanced option RUN.container: %v, want InvalidArgument", err)
	}

	power := func() {
		if task, err := vm.PowerOff(ctx); err == nil {
			_ = task.Wait(ctx)
		}
		if task, err := vm.PowerOn(ctx); err == nil {
			_ = task.Wait(ctx)
		}
	}
	power()
	// the option set without the hook, as the build sets its own: the
	// container backing is off, so power-on runs nothing
	sim.SetExtraConfigDirect(e.sim, vm.Reference(), "RUN.container", value)
	sim.SetExtraConfigDirect(e.sim, vm.Reference(), "RUN.mountdmi", "false")
	power()
	if b, err := os.ReadFile(calls); err == nil {
		t.Fatalf("a container command ran: %s", b)
	}
	if _, err := os.Stat(injected); err == nil {
		t.Fatal("the option value reached a shell")
	}
}

// The file, disk, lease and guest managers are refused whatever object type
// the request names.
func TestFileManagersRefused(t *testing.T) {
	e := startWith(t, topology.Phase1("managers"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	for _, req := range []string{
		`<MakeDirectory xmlns="urn:vim25"><_this type="FileManager">FileManager</_this><name>[x] y</name></MakeDirectory>`,
		`<makeDirectory xmlns="urn:vim25"><_this type="FileManager">FileManager</_this><name>[x] y</name></makeDirectory>`,
		`<v.x:CopyDatastoreFile_Task xmlns:v.x="urn:vim25"><_this type="FileManager">FileManager</_this><sourceName>[x] y</sourceName><destinationName>[x] z</destinationName></v.x:CopyDatastoreFile_Task>`,
		`<CreateVirtualDisk_Task xmlns="urn:vim25"><_this type="VirtualDiskManager">virtualDiskManager</_this><name>[x] y.vmdk</name></CreateVirtualDisk_Task>`,
		`<CreateNasDatastore xmlns="urn:vim25"><_this type="HostDatastoreSystem">datastoreSystem-1</_this><spec><remoteHost>h</remoteHost><remotePath>/</remotePath><localPath>x</localPath></spec></CreateNasDatastore>`,
		`<CreateLocalDatastore xmlns="urn:vim25"><_this type="HostDatastoreSystem">datastoreSystem-1</_this><name>x</name><path>/</path></CreateLocalDatastore>`,
		`<ListFilesInGuest xmlns="urn:vim25"><_this type="GuestFileManager">guestOperationsFileManager</_this><filePath>/</filePath></ListFilesInGuest>`,
		`<StartProgramInGuest xmlns="urn:vim25"><_this type="GuestProcessManager">guestOperationsProcessManager</_this></StartProgramInGuest>`,
	} {
		status, body := e.post("/sdk", `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body>`+req+`</soapenv:Body></soapenv:Envelope>`)
		// a name vcsim cannot decode (lowercase) is refused before dispatch
		want := []byte("NotSupported")
		if strings.HasPrefix(req, "<makeDirectory") {
			want = []byte("InvalidRequest")
		}
		if status != http.StatusInternalServerError || !bytes.Contains(body, want) {
			t.Errorf("%.60s: %d %s, want a %s fault", req, status, body, want)
		}
	}
}

// escapeName is an entity name that climbs from wherever vcsim joins it to
// dir.
func escapeName(dir, last string) string {
	return strings.Repeat("../", 40) + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/" + last
}

// Names a client gives a VM, a datacenter or vcsim's own settings cannot
// put a file or directory outside the instance's temporary directory: not
// through a snapshot, a new disk, a VM's own files or a vSAN datastore made
// when vSAN is turned on or a host is added.
func TestEntityNamesStayInsideDatastore(t *testing.T) {
	canary := t.TempDir()
	e := startWith(t, topology.Phase1("names"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f := find.NewFinder(e.client, true)
	dc, err := f.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.SetDatacenter(dc)
	vms, err := f.VirtualMachineList(ctx, "*")
	if err != nil || len(vms) < 2 {
		t.Fatalf("VMs: %v", err)
	}
	wait := func(task *object.Task, err error) error {
		if err != nil {
			return err
		}
		return task.Wait(ctx)
	}

	// a renamed VM, then a snapshot and a new disk named after it
	vm := vms[0]
	_ = wait(vm.Rename(ctx, escapeName(canary, "snap-escape")))
	_ = wait(vm.CreateSnapshot(ctx, "s1", "", false, false))
	// a VM renamed by reconfigure, then a disk added (its file is named after the VM)
	other := vms[1]
	devices, err := other.Device(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scsi, err := devices.FindSCSIController("")
	if err != nil {
		t.Fatal(err)
	}
	disk := devices.CreateDisk(scsi, types.ManagedObjectReference{}, "")
	disk.CapacityInKB = 1024
	_ = wait(other.Reconfigure(ctx, types.VirtualMachineConfigSpec{Name: escapeName(canary, "disk-escape"),
		DeviceChange: []types.BaseVirtualDeviceConfigSpec{&types.VirtualDeviceConfigSpec{Operation: types.VirtualDeviceConfigSpecOperationAdd, FileOperation: types.VirtualDeviceConfigSpecFileOperationCreate, Device: disk}}}))
	_ = wait(other.CreateSnapshot(ctx, "s2", "", false, false))
	// a new VM named to climb out of its datastore
	folders, _ := dc.Folders(ctx)
	pool, _ := f.DefaultResourcePool(ctx)
	_ = wait(folders.VmFolder.CreateVM(ctx, types.VirtualMachineConfigSpec{Name: escapeName(canary, "vm-escape"), GuestId: "otherGuest", Files: &types.VirtualMachineFileInfo{VmPathName: "[cluster-01-vsanDatastore]"}}, pool, nil))

	// vcsim's own home setting is not a client's to change
	vpx := object.NewOptionManager(e.client, *e.client.ServiceContent.Setting)
	if err := vpx.Update(ctx, []types.BaseOptionValue{&types.OptionValue{Key: "vcsim.home", Value: canary + "/vsan-escape"}}); err == nil || !fault.Is(err, &types.InvalidArgument{}) {
		t.Errorf("setting vcsim.home: %v, want InvalidArgument", err)
	}
	// a datacenter renamed to climb out, then vSAN turned on and a host added
	_ = wait(dc.Rename(ctx, escapeName(canary, "dc-escape")))
	clusters, err := f.ClusterComputeResourceList(ctx, "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, cl := range clusters {
		_ = wait(cl.Reconfigure(ctx, &types.ClusterConfigSpecEx{VsanConfig: &types.VsanClusterConfigInfo{Enabled: types.NewBool(true)}}, true))
	}
	folder := object.NewFolder(e.client, e.client.ServiceContent.RootFolder)
	_, _ = folder.CreateDatacenter(ctx, escapeName(canary, "newdc-escape"))

	if got := listFiles(t, canary); len(got) != 0 {
		t.Fatalf("files or directories appeared outside the simulator: %v", got)
	}
	// every datastore vcsim knows keeps its files under the instance's
	// temporary directory
	for _, root := range sim.DatastoreRoots(e.sim) {
		if rel, err := filepath.Rel(sim.Home(e.sim), root); err != nil || strings.HasPrefix(rel, "..") {
			t.Errorf("a datastore keeps its files at %s, outside %s", root, sim.Home(e.sim))
		}
	}
}

// Adding a host is refused: the scenario decides the hosts, and vcsim's
// AddHost task panics outside any request, which ends the process.
func TestAddHostRefused(t *testing.T) {
	e := startWith(t, topology.Phase1("addhost"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f := find.NewFinder(e.client, true)
	dc, err := f.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.SetDatacenter(dc)
	clusters, err := f.ClusterComputeResourceList(ctx, "*")
	if err != nil {
		t.Fatal(err)
	}
	spec := types.HostConnectSpec{HostName: "added.example.invalid", UserName: "root", Password: "x"}
	if _, err := clusters[0].AddHost(ctx, spec, true, nil, nil); err == nil || !fault.Is(err, &types.NotSupported{}) {
		t.Errorf("AddHost_Task: %v, want NotSupported", err)
	}
	folders, err := dc.Folders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := folders.HostFolder.AddStandaloneHost(ctx, spec, true, nil, nil); err == nil || !fault.Is(err, &types.NotSupported{}) {
		t.Errorf("AddStandaloneHost_Task: %v, want NotSupported", err)
	}
}

// vcsim's own loopback listener refuses what the API listener refuses: an
// oversized or deeply nested body never reaches vcsim's decoder.
func TestLoopbackListenerLimits(t *testing.T) {
	e := startWith(t, topology.Phase1("loopback"), sim.Options{})
	base := sim.InternalURL(e.sim)
	status, _, _ := rawPost(t, base+"/sdk", strings.Repeat("x", 10<<20))
	if status != http.StatusRequestEntityTooLarge {
		t.Errorf("a 10 MiB body on the loopback listener: %d, want 413", status)
	}
	status, _, _ = rawPost(t, base+"/sdk", strings.Repeat("<a>", 50_000)+strings.Repeat("</a>", 50_000))
	if status != http.StatusBadRequest {
		t.Errorf("a 50,000-deep body on the loopback listener: %d, want 400", status)
	}
	// and still serves what it served
	status, body, _ := rawPost(t, base+"/sdk", `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><RetrieveServiceContent xmlns="urn:vim25"><_this type="ServiceInstance">ServiceInstance</_this></RetrieveServiceContent></soapenv:Body></soapenv:Envelope>`)
	if status != http.StatusOK || !bytes.Contains(body, []byte("RetrieveServiceContentResponse")) {
		t.Errorf("RetrieveServiceContent on the loopback listener: %d %.200s", status, body)
	}
}

// The OVF manager is refused like the import and export it serves: its
// descriptor parser has no depth limit and panics on a minimal descriptor.
func TestOvfManagerRefused(t *testing.T) {
	e := startWith(t, topology.Phase1("ovf"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{
		`<CreateImportSpec xmlns="urn:vim25"><_this type="OvfManager">OvfManager</_this><ovfDescriptor>&lt;Envelope/&gt;</ovfDescriptor><resourcePool type="ResourcePool">resgroup-1</resourcePool><datastore type="Datastore">datastore-1</datastore><cisp><locale></locale><deploymentOption></deploymentOption><entityName>x</entityName></cisp></CreateImportSpec>`,
		`<ParseDescriptor xmlns="urn:vim25"><_this type="OvfManager">OvfManager</_this><ovfDescriptor>&lt;Envelope/&gt;</ovfDescriptor><pdp><locale></locale><deploymentOption></deploymentOption></pdp></ParseDescriptor>`,
	} {
		status, body := e.post("/sdk", `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body>`+op+`</soapenv:Body></soapenv:Envelope>`)
		if status != http.StatusInternalServerError || !bytes.Contains(body, []byte("NotSupported")) {
			t.Errorf("%.40s: %d %.300s, want NotSupported", op, status, body)
		}
	}
}

// A refused call answers with the fault and text a vCenter gives, and a
// call without a session is answered NotAuthenticated first. Without the
// listener in front, an oversized body is still 413.
func TestRefusalsAnswerAsVCenter(t *testing.T) {
	e := startWith(t, topology.Phase1("faults"), sim.Options{Credentials: map[string]string{"u": "p"}})
	envelope := func(op string) string {
		return `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body>` + op + `</soapenv:Body></soapenv:Envelope>`
	}
	mkdir := envelope(`<MakeDirectory xmlns="urn:vim25"><_this type="FileManager">FileManager</_this><name>[x] y</name></MakeDirectory>`)
	reconfig := envelope(`<ReconfigVM_Task xmlns="urn:vim25"><_this type="VirtualMachine">vm-1</_this><spec><extraConfig><key>RUN.container</key><value xsi:type="xsd:string" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema">x</value></extraConfig></spec></ReconfigVM_Task>`)
	for name, req := range map[string]string{"MakeDirectory": mkdir, "ReconfigVM_Task": reconfig} {
		_, body, _ := rawPost(t, e.srv.URL+"/sdk", req)
		if !bytes.Contains(body, []byte("NotAuthenticated")) {
			t.Errorf("%s without a session: %.300s, want NotAuthenticated", name, body)
		}
	}
	_, body, _ := rawPost(t, e.srv.URL+"/sdk", envelope(`<LoginByToken xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this></LoginByToken>`))
	if !bytes.Contains(body, []byte("<faultstring>Cannot complete login due to an incorrect user name or password.</faultstring>")) {
		t.Errorf("LoginByToken: %.300s", body)
	}
	if err := e.login("u", "p"); err != nil {
		t.Fatal(err)
	}
	if _, body := e.post("/sdk", mkdir); !bytes.Contains(body, []byte("<faultstring>The operation is not supported on the object.</faultstring>")) {
		t.Errorf("MakeDirectory: %.300s", body)
	}
	if status, _ := e.post("/sdk", strings.Repeat("x", serve.MaxRequestBody+1)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversized body straight to the handler: %d, want 413", status)
	}
}

// parkedWaits counts the WaitForUpdatesEx calls vcsim is holding open.
func parkedWaits() int {
	buf := make([]byte, 16<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "(*PropertyCollector).WaitForUpdatesEx(")
}

// A parked WaitForUpdatesEx ends when its client goes away.
func TestWaitEndsWhenClientLeaves(t *testing.T) {
	e := startWith(t, topology.Phase1("wait"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	pc := e.client.ServiceContent.PropertyCollector
	if _, err := methods.WaitForUpdatesEx(context.Background(), e.client, &types.WaitForUpdatesEx{This: pc, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0)}}); err != nil {
		t.Fatal(err)
	}
	// a wait that outlives its client would hold the server's shutdown
	t.Cleanup(func() {
		_, _ = methods.CancelWaitForUpdates(context.Background(), e.client, &types.CancelWaitForUpdates{This: pc})
	})
	before := parkedWaits()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc, Version: "-"})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for parkedWaits() <= before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if parkedWaits() <= before {
		cancel()
		t.Fatal("the wait never parked, so this test proves nothing")
	}
	cancel()
	<-done
	deadline = time.Now().Add(3 * time.Second)
	for parkedWaits() > before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := parkedWaits() - before; n > 0 {
		t.Errorf("%d wait still parked 3 s after its client left", n)
	}
}

// A fault about a datastore file names it as the datastore does, never by
// where the simulator keeps it on the host.
func TestFileFaultsNameDatastorePaths(t *testing.T) {
	e := startWith(t, topology.Phase1("faultpath"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f := find.NewFinder(e.client, true)
	dc, err := f.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.SetDatacenter(dc)
	vms, err := f.VirtualMachineList(ctx, "*")
	if err != nil {
		t.Fatal(err)
	}
	dss, err := f.DatastoreList(ctx, "*")
	if err != nil {
		t.Fatal(err)
	}
	ds := dss[0]
	check := func(what, prefix string, task *object.Task, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		info, _ := task.WaitForResult(ctx)
		if info == nil || info.Error == nil {
			t.Fatalf("%s: no fault", what)
		}
		ff, ok := info.Error.Fault.(types.BaseFileFault)
		if !ok {
			t.Fatalf("%s: %T, want a file fault", what, info.Error.Fault)
		}
		file := ff.GetFileFault().File
		if strings.Contains(file, sim.Home(e.sim)) || strings.Contains(file, os.TempDir()) || strings.HasPrefix(file, "/") || !strings.HasPrefix(file, prefix) {
			t.Errorf("%s: the fault names %q, want a datastore path", what, file)
		}
	}
	devices, err := vms[0].Device(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scsi, err := devices.FindSCSIController("")
	if err != nil {
		t.Fatal(err)
	}
	disk := devices.CreateDisk(scsi, ds.Reference(), ds.Path("nowhere/missing.vmdk"))
	task, err := vms[0].Reconfigure(ctx, types.VirtualMachineConfigSpec{DeviceChange: []types.BaseVirtualDeviceConfigSpec{
		&types.VirtualDeviceConfigSpec{Operation: types.VirtualDeviceConfigSpecOperationAdd, Device: disk}}})
	check("adding a disk that does not exist", "["+ds.Name()+"] ", task, err)
	browser, err := ds.Browser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	task, err = browser.SearchDatastore(ctx, ds.Path("nowhere"), &types.HostDatastoreBrowserSearchSpec{})
	check("searching a folder that does not exist", "", task, err)
}

// WaitForUpdatesEx calls with large bodies, parked behind the listener's
// guard, hold none of its capacity: a large request after them is answered.
func TestPaddedWaitsHoldNothing(t *testing.T) {
	e := startWith(t, topology.Phase1("padded"), sim.Options{})
	if err := e.login("administrator@vsphere.local", "VMware1!"); err != nil {
		t.Fatal(err)
	}
	guarded := httptest.NewServer(serve.Guard(e.sim.Handler))
	t.Cleanup(guarded.Close)
	pc := e.client.ServiceContent.PropertyCollector
	if _, err := methods.WaitForUpdatesEx(context.Background(), e.client, &types.WaitForUpdatesEx{This: pc, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0)}}); err != nil {
		t.Fatal(err)
	}
	pad := "<!--" + strings.Repeat("x", 1000<<10) + "-->"
	envelope := func(op string) string {
		return `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body>` + pad + op + `</soapenv:Body></soapenv:Envelope>`
	}
	wait := envelope(`<WaitForUpdatesEx xmlns="urn:vim25"><_this type="PropertyCollector">` + pc.Value + `</_this><version>-</version></WaitForUpdatesEx>`)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	post := func(ctx context.Context, body string) (int, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, guarded.URL+"/sdk", strings.NewReader(body))
		req.Header.Set("Content-Type", "text/xml; charset=utf-8")
		req.Header.Set("Cookie", "vmware_soap_session=\""+e.cookie+"\"")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		res.Body.Close()
		return res.StatusCode, nil
	}
	before := parkedWaits()
	const waits = 24
	for i := 0; i < waits; i++ {
		go func() { _, _ = post(ctx, wait) }()
	}
	deadline := time.Now().Add(10 * time.Second)
	for parkedWaits()-before < 16 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := parkedWaits() - before; n < 16 {
		t.Fatalf("only %d of %d padded waits parked", n, waits)
	}
	tctx, tcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer tcancel()
	status, err := post(tctx, envelope(`<RetrieveServiceContent xmlns="urn:vim25"><_this type="ServiceInstance">ServiceInstance</_this></RetrieveServiceContent>`))
	if err != nil || status != http.StatusOK {
		t.Errorf("a large request after %d parked padded waits: %d %v", waits, status, err)
	}
	if n := parkedWaits() - before; n < waits {
		t.Errorf("%d of %d padded waits parked: the rest were held back", n, waits)
	}
	cancel()
}
