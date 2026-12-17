package sim

import (
	"reflect"
	"strings"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/serve"
)

// refusedLogins are vcsim's sign-ins that take no password: LoginByToken
// accepts any unsigned SAML assertion, the extension logins any certificate
// or name, and ImpersonateUser turns any session into any user. A vCenter
// refuses all of them from a stranger; the simulator issues nothing they
// could legitimately carry, so it refuses them from everyone.
var refusedLogins = map[string]bool{
	"loginbytoken":                  true,
	"loginbysspi":                   true,
	"loginextensionbycertificate":   true,
	"loginextensionbysubjectname":   true,
	"loginextensionbysessionticket": true,
	"impersonateuser":               true,
}

// refusedManagers are the managed object types whose every method reads,
// writes or deletes files, or runs something in a guest: none of the
// simulator's clients needs them, and vcsim backs them with the real
// filesystem or a container runtime.
var refusedManagers = map[string]bool{
	"filemanager":                  true,
	"virtualdiskmanager":           true,
	"vstorageobjectmanagerbase":    true,
	"vcentervstorageobjectmanager": true,
	"hostvstorageobjectmanager":    true,
	"httpnfclease":                 true,
	"guestoperationsmanager":       true,
	"guestfilemanager":             true,
	"guestprocessmanager":          true,
	"guestauthmanager":             true,
	"guestaliasmanager":            true,
	"guestwindowsregistrymanager":  true,
	"datastorenamespacemanager":    true,
	"ovfmanager":                   true,
}

// refusedMethods are the file, disk, lease, guest and datastore-creation
// methods by name (lowercase, without _Task), whatever object they name.
var refusedMethods = map[string]bool{}

func init() {
	for _, name := range strings.Fields(`
		MakeDirectory DeleteDatastoreFile MoveDatastoreFile CopyDatastoreFile
		CreateVirtualDisk DeleteVirtualDisk MoveVirtualDisk CopyVirtualDisk ExtendVirtualDisk
		InflateVirtualDisk EagerZeroVirtualDisk ZeroFillVirtualDisk ShrinkVirtualDisk DefragmentVirtualDisk
		QueryVirtualDiskUuid SetVirtualDiskUuid QueryVirtualDiskInfo QueryVirtualDiskFragmentation QueryVirtualDiskGeometry
		ImportUnmanagedSnapshot ReleaseManagedSnapshot
		RegisterDisk CreateDisk DeleteVStorageObject ExtendDisk InflateDisk_Task CloneVStorageObject
		RelocateVStorageObject RenameVStorageObject ReconcileDatastoreInventory
		VStorageObjectCreateSnapshot DeleteSnapshot RevertVStorageObject RetrieveSnapshotInfo
		HttpNfcLeaseComplete HttpNfcLeaseAbort HttpNfcLeaseProgress HttpNfcLeaseGetManifest
		HttpNfcLeaseSetManifestChecksumType HttpNfcLeaseProbeUrls HttpNfcLeasePullFromUrls
		ExportVm ExportVApp ImportVApp ExportSnapshot
		InitiateFileTransferToGuest InitiateFileTransferFromGuest StartProgramInGuest
		ListProcessesInGuest TerminateProcessInGuest ReadEnvironmentVariableInGuest
		CreateTemporaryFileInGuest CreateTemporaryDirectoryInGuest ListFilesInGuest
		DeleteFileInGuest DeleteDirectoryInGuest MakeDirectoryInGuest MoveFileInGuest
		MoveDirectoryInGuest ChangeFileAttributesInGuest
		CreateLocalDatastore CreateNasDatastore CreateVmfsDatastore CreateVvolDatastore
		ExpandVmfsDatastore ExtendVmfsDatastore
		ConvertNamespacePathToUuidPath
		CreateImportSpec ParseDescriptor ValidateHost CreateDescriptor
		AddHost AddStandaloneHost
	`) {
		refusedMethods[methodKey(name)] = true
	}
}

// methodKey is a method name as vcsim dispatches it, folded: vcsim title-cases
// the element name and maps _Task to a suffix, so the comparison ignores case
// and the suffix.
func methodKey(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.TrimSuffix(name, "_task")
	return strings.TrimSuffix(name, "task")
}

// denyMethod is vcsim's dispatch hook (Registry.Handler). It sees every SOAP
// call after the body is decoded, on every listener vcsim serves, so no XML
// spelling of the operation and no route around the API listener's own
// checks gets past it. It refuses the passwordless logins, the file, disk,
// lease, guest and datastore-creation methods, and any option value a client
// sends whose key begins RUN. or guestinfo.: vcsim reads those keys as a
// container image and its arguments, and runs them on power-on. The
// simulator's own inventory build calls vcsim's Go methods directly and does
// not pass through here.
func denyMethod(ctx *simulator.Context, m *simulator.Method) (mo.Reference, types.BaseMethodFault) {
	if ctx != nil {
		// the body is decoded: its slot is free before the call runs
		// (a WaitForUpdatesEx may run for many minutes)
		serve.Release(ctx.Request())
	}
	name := methodKey(m.Name)
	if refusedLogins[name] {
		return nil, new(types.InvalidLogin)
	}
	if ctx != nil && ctx.Session == nil && !anonymous[name] {
		// vcsim answers NotAuthenticated, as a vCenter does, before
		// anything else about the call
		return nil, nil
	}
	if refusedManagers[strings.ToLower(m.This.Type)] || refusedMethods[name] || refusedObject(ctx, m.This) {
		return nil, &types.NotSupported{}
	}
	if key, ok := runOption(reflect.ValueOf(m.Body), 0); ok {
		return nil, &types.InvalidArgument{InvalidProperty: key}
	}
	return nil, nil
}

// anonymous are the methods vcsim answers without a session.
var anonymous = map[string]bool{
	"login": true, "retrieveservicecontent": true, "retrieveinternalcontent": true,
	"pbmretrieveservicecontent": true, "fetch": true, "retrieveproperties": true, "retrievepropertiesex": true,
	"list": true, "gettrustedcertificates": true, "clonesession": true,
}

// faultString is the text a vCenter gives with each fault denyMethod returns.
func faultString(f types.BaseMethodFault) string {
	switch f := f.(type) {
	case *types.InvalidLogin:
		return "Cannot complete login due to an incorrect user name or password."
	case *types.NotSupported:
		return "The operation is not supported on the object."
	case *types.InvalidArgument:
		return "A specified parameter was not correct: " + f.InvalidProperty
	}
	return ""
}

// refusedObject reports whether ref names one of the refused managers,
// judged by the object vcsim would dispatch to rather than the type the
// request claims.
func refusedObject(ctx *simulator.Context, ref types.ManagedObjectReference) bool {
	if ctx == nil || ctx.Map == nil {
		return false
	}
	switch ctx.Map.Get(ref).(type) {
	case *simulator.FileManager, *simulator.VirtualDiskManager, *simulator.VcenterVStorageObjectManager,
		*simulator.HttpNfcLease, *simulator.GuestOperationsManager, *simulator.GuestFileManager,
		*simulator.GuestProcessManager, *simulator.DatastoreNamespaceManager, *simulator.OvfManager:
		return true
	}
	return false
}

// runOption finds an option value whose key begins RUN. or guestinfo., or
// vcsim. (vcsim's own settings, such as the directory it makes vSAN
// datastores in), anywhere in a decoded request: a VM's extraConfig in a create, clone,
// reconfigure or instant clone spec, a host's advanced options, or any other
// option list. The walk is bounded; a body nested past the bound is refused.
func runOption(v reflect.Value, depth int) (string, bool) {
	if depth > 1024 {
		return "nesting", true
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return "", false
		}
		return runOption(v.Elem(), depth+1)
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(types.OptionValue{}) {
			key := strings.ToLower(strings.TrimSpace(v.FieldByName("Key").String()))
			if strings.HasPrefix(key, "run.") || strings.HasPrefix(key, "guestinfo.") || strings.HasPrefix(key, "vcsim.") {
				return v.FieldByName("Key").String(), true
			}
		}
		for i := 0; i < v.NumField(); i++ {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			if key, ok := runOption(v.Field(i), depth+1); ok {
				return key, true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if key, ok := runOption(v.Index(i), depth+1); ok {
				return key, true
			}
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			if key, ok := runOption(iter.Value(), depth+1); ok {
				return key, true
			}
		}
	}
	return "", false
}
