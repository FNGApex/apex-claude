package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"apex/internal/swarm"
)

func TestSwarmDaemonPermissionBlocksStoreFallback(t *testing.T) {
	dir, stateDir, id := swarmFixture(t)
	before := treeSnapshot(t, stateDir)
	denied := func(state string) (swarm.DaemonInfo, error) {
		if state != stateDir {
			t.Fatal("unexpected discovery directory")
		}
		return swarm.DaemonInfo{}, &os.PathError{
			Op: "open", Path: filepath.Join(state, testToken, "swarmd.json"), Err: os.ErrPermission,
		}
	}

	for _, verb := range remoteVerbs(id) {
		var out bytes.Buffer
		var secrets []string
		rc, err := runSwarm(dir, verb, &out, &secrets, denied)
		if rc != 2 || !errors.Is(err, os.ErrPermission) || err.Error() != "cannot read swarmd.json: permission denied" {
			t.Errorf("%v: rc=%d err=%v, want fixed permission error", verb, rc, err)
		}
		if out.Len() != 0 {
			t.Errorf("%v: returned output despite denied discovery", verb)
		}
	}
	if !reflect.DeepEqual(before, treeSnapshot(t, stateDir)) {
		t.Fatal("local state changed despite denied discovery")
	}
}
