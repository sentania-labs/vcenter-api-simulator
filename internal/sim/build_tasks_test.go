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

// historyEntries is every task a new task history collector over
// everything holds, each once: its latest page at the largest page size,
// and what reading on from its start returns.
func historyEntries(t *testing.T, e *env) []types.TaskInfo {
	t.Helper()
	ctx := context.Background()
	made, err := methods.CreateCollectorForTasks(ctx, e.client, &types.CreateCollectorForTasks{This: *e.client.ServiceContent.TaskManager})
	if err != nil {
		t.Fatal(err)
	}
	c := made.Returnval
	if _, err := methods.SetCollectorPageSize(ctx, e.client, &types.SetCollectorPageSize{This: c, MaxCount: 1000}); err != nil {
		t.Fatal(err)
	}
	var page mo.TaskHistoryCollector
	if err := property.DefaultCollector(e.client).RetrieveOne(ctx, c, []string{"latestPage"}, &page); err != nil {
		t.Fatal(err)
	}
	if _, err := methods.RewindCollector(ctx, e.client, &types.RewindCollector{This: c}); err != nil {
		t.Fatal(err)
	}
	next, err := methods.ReadNextTasks(ctx, e.client, &types.ReadNextTasks{This: c, MaxCount: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var entries []types.TaskInfo
	seen := map[string]bool{}
	for _, info := range append(page.LatestPage, next.Returnval...) {
		if !seen[info.Key] {
			seen[info.Key] = true
			entries = append(entries, info)
		}
	}
	return entries
}

// Every task the task history names can be read. The build's own tasks are
// no objects any more, so the history does not list them either: an entry
// whose TaskInfo.task answers ManagedObjectNotFound seconds after it
// finished is nothing a vCenter shows.
func TestTaskHistoryNamesOnlyReadableTasks(t *testing.T) {
	e := buildExample(t, "storage")
	ctx := context.Background()
	pc := property.DefaultCollector(e.client)
	check := func(when string, want int) {
		t.Helper()
		entries := historyEntries(t, e)
		if len(entries) != want {
			t.Errorf("%s: the task history holds %d entries, want %d", when, len(entries), want)
		}
		bad := 0
		for _, info := range entries {
			var read mo.Task
			if err := pc.RetrieveOne(ctx, info.Task, []string{"info"}, &read); err != nil {
				if bad++; bad <= 3 {
					t.Errorf("%s: history entry %s (%s) names a task that cannot be read: %v", when, info.Key, info.DescriptionId, err)
				}
			}
		}
		if bad > 3 {
			t.Errorf("%s: and %d more", when, bad-3)
		}
	}
	check("after the build", 0)
	task, err := object.NewVirtualMachine(e.client, e.cl().VMs[0]).PowerOff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := task.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	check("after a tool's task", 1)
}

// A task a tool starts after the build is what it was: an object a tool can
// read, listed as recent by the task manager and by its entity, and the one
// entry of a task history collector made before it.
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
	if len(before.LatestPage) != 0 {
		t.Errorf("the task history lists %d of the build's tasks", len(before.LatestPage))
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
	if len(after.LatestPage) != 1 || after.LatestPage[0].Key != ref.Value || after.LatestPage[0].State != types.TaskInfoStateSuccess {
		t.Errorf("the task history is not the tool's task alone: %+v", after.LatestPage)
	}
}
