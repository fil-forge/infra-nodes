package node

// The port of lib.test.sh's cases on lib/openbao.sh: moving OpenBao's store
// aside, and a drill's rollback putting it back, on a node where the raft
// directory shares its parent's filesystem (staging) and on one where it is
// a mount point of its own (prod/us-east-2's control/openbao dataset).
//
// bash's stub mv logged every rename; Files renames in-process, so a case
// tells a rename from a copy by whether the directory kept its inode.

import (
	"testing"
)

func TestMovingTheStoreAside(t *testing.T) {
	t.Parallel()
	dest := lbControl + "/openbao.damaged-1"

	t.Run("raft directory on its parent's filesystem", func(t *testing.T) {
		t.Parallel()
		s := lbNewStore(t)
		store := s.inode(lbControl + "/openbao")
		s.run(func() { s.n.MoveBaoStoreAside(dest) })
		s.Check(s.status == 0, "succeeds")
		s.Check(s.same(store, dest), "renames the store")
		s.Check(!s.Run.RanPrefix("cp "), "copies nothing")
		s.Check(s.holdsStore(dest, "store"), "the destination holds the store")
		s.Check(s.isEmptyDir(lbControl+"/openbao"), "leaves an empty raft directory")
		s.Check(s.Mode(lbControl+"/openbao") == 0o700, "with the store's mode")
	})

	t.Run("raft directory that is a mount point", func(t *testing.T) {
		t.Parallel()
		s := lbNewStore(t)
		s.asMount()
		mount := s.inode(lbControl + "/openbao")
		s.run(func() { s.n.MoveBaoStoreAside(dest) })
		s.Check(s.status == 0, "succeeds")
		s.Check(s.same(mount, lbControl+"/openbao"), "does not rename the mount point")
		s.Check(s.holdsStore(dest, "store"), "the destination holds the store")
		s.Check(s.isEmptyDir(lbControl+"/openbao"), "leaves the mount point empty")
	})

	t.Run("raft directory that is a mount point, copy fails", func(t *testing.T) {
		t.Parallel()
		s := lbNewStore(t)
		s.asMount()
		s.cpFails = true
		s.run(func() { s.n.MoveBaoStoreAside(dest) })
		s.Check(s.status != 0, "fails")
		s.Check(s.said("is unchanged"), "says the store is unchanged")
		s.Check(s.holdsStore(lbControl+"/openbao", "store"), "leaves the store where it was")
		s.Check(!s.Exists(dest), "leaves no partial destination")
	})

	t.Run("destination already there", func(t *testing.T) {
		t.Parallel()
		s := lbNewStore(t)
		s.asMount()
		s.Mkdir(dest)
		s.run(func() { s.n.MoveBaoStoreAside(dest) })
		s.Check(s.status != 0, "fails")
		s.Check(s.holdsStore(lbControl+"/openbao", "store"), "leaves the store where it was")
	})

	t.Run("OpenBao still running", func(t *testing.T) {
		t.Parallel()
		s := lbNewStore(t)
		s.asMount()
		s.baoRunning = true
		s.run(func() { s.n.MoveBaoStoreAside(dest) })
		s.Check(s.status != 0, "fails")
		s.Check(s.said("filone-openbao is running"), "says OpenBao is running")
		s.Check(!s.Run.RanPrefix("cp "), "copies nothing")
		s.Check(s.holdsStore(lbControl+"/openbao", "store"), "leaves the store where it was")
		s.Check(!s.Exists(dest), "leaves no destination")
	})
}

func TestADrillsRollback(t *testing.T) {
	t.Parallel()
	drill := lbControl + "/drill"

	t.Run("rollback, raft directory on its parent's filesystem", func(t *testing.T) {
		t.Parallel()
		s := lbNewStore(t)
		s.drillThenRestore()
		restored, original := s.inode(lbControl+"/openbao"), s.inode(drill+"/openbao")
		s.run(func() { s.n.MoveDirBack(lbControl+"/openbao", drill+"/openbao", drill+"/openbao.restored") })
		s.Check(s.status == 0, "succeeds")
		s.Check(s.same(restored, drill+"/openbao.restored"), "renames the restored store aside")
		s.Check(s.same(original, lbControl+"/openbao"), "renames the original back")
		s.Check(s.holdsStore(lbControl+"/openbao", "store"), "the original store is back")
		s.Check(s.holdsStore(drill+"/openbao.restored", "restored"), "the restored store is kept")
	})

	t.Run("rollback, raft directory that is a mount point", func(t *testing.T) {
		t.Parallel()
		s := lbNewStore(t)
		s.asMount()
		s.drillThenRestore()
		mount := s.inode(lbControl + "/openbao")
		s.run(func() { s.n.MoveDirBack(lbControl+"/openbao", drill+"/openbao", drill+"/openbao.restored") })
		s.Check(s.status == 0, "succeeds")
		s.Check(s.same(mount, lbControl+"/openbao"), "does not rename the mount point")
		s.Check(s.holdsStore(lbControl+"/openbao", "store"), "the original store is back")
		s.Check(s.holdsStore(drill+"/openbao.restored", "restored"), "the restored store is kept")
		s.Check(s.holdsStore(drill+"/openbao.rolled-back", "store"), "the copy moved aside is kept under another name")
		s.Check(!s.Exists(drill+"/openbao"), "a second run finds nothing to put back")
	})
}
