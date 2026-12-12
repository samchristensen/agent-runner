package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestVMViews(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	l := &Launcher{vmPrefix: "hubw", pauseAfter: 10 * time.Minute, deleteAfter: 72 * time.Hour, staleAfter: 2 * time.Hour, orphanAfter: 30 * time.Minute}
	s := &Server{store: store, broker: &Broker{}, launcher: l}

	busy, err := store.CreateTask(ctx, TaskInput{VM: "hubw-busy", Harness: "opencode", Title: "busy", Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	store.SetWorkerState(ctx, busy.ID, "running", "")
	gone, _ := store.CreateTask(ctx, TaskInput{VM: "hubw-gone", Harness: "opencode", Title: "gone", Prompt: "p"})
	store.SetWorkerState(ctx, gone.ID, "deleted", "")

	created := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	// A fresh cache means no call to exe.dev.
	l.vmCache.at = time.Now()
	l.vmCache.vms = []exeVM{
		{Name: "hubw-busy", Status: "running", CreatedAt: created},
		{Name: "hubw-gone", Status: "running", CreatedAt: created},
		{Name: "hubw-stray", Status: "paused", CreatedAt: created},
	}
	vms, _, err := s.vmViews(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]VMView{}
	for _, v := range vms {
		got[v.Name] = v
	}
	if v := got["hubw-busy"]; v.Orphan || v.Lingering || v.ThreadID != busy.ID || v.ThreadTitle != "busy" || v.NextAction != "pause" {
		t.Errorf("busy: %+v", v)
	}
	if v := got["hubw-gone"]; !v.Orphan || !v.Lingering || v.NextAction != "delete" {
		t.Errorf("gone (hub thinks deleted, still running): %+v", v)
	}
	if v := got["hubw-stray"]; !v.Orphan || v.Lingering || v.ThreadID != 0 {
		t.Errorf("stray: %+v", v)
	}
	if vms[0].Name != "hubw-gone" {
		t.Errorf("lingering VMs should sort first, got %s", vms[0].Name)
	}
}
