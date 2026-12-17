package sim_test

import (
	"context"
	"testing"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/sim"
)

// The build registers no task of its own: a new vCenter has no recent
// tasks, on the task manager or on any object, and no Task object.
func TestBuildKeepsNoTasks(t *testing.T) {
	e := buildExample(t, "storage")
	ctx := context.Background()
	pc := property.DefaultCollector(e.client)
	for _, ref := range sim.AllReferences(e.sim) {
		if ref.Type == "Task" {
			t.Errorf("%v is registered after the build", ref)
		}
	}
	var tm mo.TaskManager
	if err := pc.RetrieveOne(ctx, *e.client.ServiceContent.TaskManager, []string{"recentTask"}, &tm); err != nil {
		t.Fatal(err)
	}
	if len(tm.RecentTask) != 0 {
		t.Errorf("the task manager lists %d recent tasks after the build", len(tm.RecentTask))
	}
	cl := e.cl()
	for _, ref := range append([]types.ManagedObjectReference{cl.Ref, e.client.ServiceContent.RootFolder}, append(cl.Hosts, cl.VMs...)...) {
		var entity mo.ManagedEntity
		if err := pc.RetrieveOne(ctx, ref, []string{"recentTask"}, &entity); err != nil {
			t.Fatal(err)
		}
		if len(entity.RecentTask) != 0 {
			t.Errorf("%v lists %d recent tasks after the build", ref, len(entity.RecentTask))
		}
	}
}

// A task a tool starts after the build is what it was: an object a tool can
// read, listed as recent by the task manager and by its entity, and the
// newest entry of a task history collector, ahead of what the build did.
func TestToolTaskAfterBuild(t *testing.T) {
	e := buildExample(t, "storage")
	ctx := context.Background()
	pc := property.DefaultCollector(e.client)
	vm := e.cl().VMs[0]
	history, err := methods.CreateCollectorForTasks(ctx, e.client, &types.CreateCollectorForTasks{This: *e.client.ServiceContent.TaskManager})
	if err != nil {
		t.Fatal(err)
	}
	var before mo.TaskHistoryCollector
	if err := pc.RetrieveOne(ctx, history.Returnval, []string{"latestPage"}, &before); err != nil {
		t.Fatal(err)
	}
	built := false
	for _, info := range before.LatestPage {
		built = built || info.DescriptionId == "Folder.createVm"
	}
	if !built {
		t.Errorf("the task history does not list the creation of a VM: %d entries", len(before.LatestPage))
	}

	task, err := object.NewVirtualMachine(e.client, vm).PowerOff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := task.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ref := task.Reference()
	var read mo.Task
	if err := pc.RetrieveOne(ctx, ref, []string{"info"}, &read); err != nil {
		t.Fatal(err)
	}
	if read.Info.State != types.TaskInfoStateSuccess || read.Info.Entity == nil || *read.Info.Entity != vm || read.Info.DescriptionId != "VirtualMachine.powerOff" {
		t.Errorf("task info: %+v", read.Info)
	}
	var tm mo.TaskManager
	if err := pc.RetrieveOne(ctx, *e.client.ServiceContent.TaskManager, []string{"recentTask"}, &tm); err != nil {
		t.Fatal(err)
	}
	if len(tm.RecentTask) != 1 || tm.RecentTask[0] != ref {
		t.Errorf("task manager recentTask: %v, want only %v", tm.RecentTask, ref)
	}
	var entity mo.ManagedEntity
	if err := pc.RetrieveOne(ctx, vm, []string{"recentTask"}, &entity); err != nil {
		t.Fatal(err)
	}
	if len(entity.RecentTask) != 1 || entity.RecentTask[0] != ref {
		t.Errorf("VM recentTask: %v, want only %v", entity.RecentTask, ref)
	}
	var after mo.TaskHistoryCollector
	if err := pc.RetrieveOne(ctx, history.Returnval, []string{"latestPage"}, &after); err != nil {
		t.Fatal(err)
	}
	if len(after.LatestPage) == 0 || after.LatestPage[0].Key != ref.Value || after.LatestPage[0].State != types.TaskInfoStateSuccess {
		t.Errorf("the newest entry of the task history is not the tool's task: %+v", after.LatestPage)
	}
}
