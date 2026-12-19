package sim

import (
	"bytes"
	"net/http"
	"reflect"

	"github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vim25/xml"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// A tool's change to the inventory that its owner does not record is lost
// when the vCenter is rebuilt or restarted: a name, an alarm, a permission,
// a folder. An edit made in place would keep it, and so leave a vCenter
// that is not the one the rebuild leaves. The simulator notes the first
// such change, and from then until the vCenter is rebuilt, an edit is made
// by a rebuild.

// keptWrite reports an /sdk operation whose effect outlives a rebuild, or
// that has none: a read, a size or power change the owner records, the
// license marker.
func keptWrite(op string, body []byte) bool {
	if readOperation(op) {
		return true
	}
	switch op {
	case "", "SetLocale", "AcquireCloneTicket", "AcquireGenericServiceTicket", "LoginBySessionTicket", "TerminateSession", "CancelTask", "RefreshStorageInfo":
		// a session's own, a task's history, or nothing the model keeps
		return true
	case "PowerOnVM_Task", "PowerOffVM_Task", "ShutdownGuest":
		// Activity's snapshot reads every VM's power state
		return true
	case "ReconfigVM_Task":
		// the size a tool gives a VM is kept in the scenario; nothing else
		return onlyResize(body)
	case "RegisterExtension", "UpdateExtension", "UnregisterExtension":
		return bytes.Contains(body, []byte(scenario.LicenseManagedKey))
	}
	return false
}

// onlyResize reports a reconfiguration that sets the number of vCPUs or the
// memory, and nothing else.
func onlyResize(body []byte) bool {
	var req struct {
		XMLName xml.Name                       `xml:"ReconfigVM_Task"`
		Spec    types.VirtualMachineConfigSpec `xml:"spec"`
	}
	if err := decodeOperation(body, &req); err != nil {
		return false
	}
	spec := req.Spec
	if spec.NumCPUs == 0 && spec.MemoryMB == 0 {
		return false
	}
	spec.NumCPUs, spec.MemoryMB, spec.ChangeVersion = 0, 0, ""
	return reflect.ValueOf(spec).IsZero()
}

// noteToolWrite records that a tool changed what a rebuild does not keep.
func (s *Simulator) noteToolWrite(op string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.toolWrite == "" {
		s.toolWrite = op
	}
}

// unkeptToolWrite is the first change a tool made that a rebuild does not
// keep, or "".
func (s *Simulator) unkeptToolWrite() string {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.toolWrite
}

// writeStatus remembers whether a response said the call succeeded.
type writeStatus struct {
	http.ResponseWriter
	status int
}

func (w *writeStatus) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *writeStatus) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *writeStatus) ok() bool { return w.status != 0 && w.status < http.StatusMultipleChoices }

// writeOperation is the request's operation, for telling which tool writes
// a rebuild keeps. It is read in one pass that stops at the operation's
// name (soapOperation decodes the whole body twice, which every request
// would pay, and a wait's body can be large). It is not for deciding what
// a request may do: soapOperation follows vcsim's decoding exactly.
func writeOperation(data []byte) string {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	depth := 0
	for {
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			if _, end := token.(xml.EndElement); end {
				return ""
			}
			continue
		}
		switch {
		case depth == 0 && start.Name.Local == "Envelope":
			depth = 1
		case depth == 1 && start.Name.Local == "Header":
			if decoder.Skip() != nil {
				return ""
			}
		case depth == 1 && start.Name.Local == "Body":
			depth = 2
		case depth == 2:
			return start.Name.Local
		default:
			return ""
		}
	}
}
