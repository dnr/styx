package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/anatol/devmapper.go"
	"github.com/dnr/styx/erofs"
	"go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
)

const slabBytes = 1 << 40
const metaBytes = 15 << 30 // kernel limit is 16 GiB
// TODO: reconsider this size
const slabFlushChBufferSize = 10000
const slabFlushWait = 1 * time.Second
const slabFlushMax = 1000

type (
	slabFds struct {
		id, tp      uint16
		read, write int32
	}
	// tables are read concurrently through an atomic.Pointer, they must be immutable.
	// usage must be synchronized before shutdown.
	slabFdTable []slabFds

	slabState struct {
		tp      uint16
		closing bool // protected by stateLock; excludes incomplete teardown from FD snapshots

		// clone and file slabs:
		readFd  int
		writeFd int
		flushCh chan erofs.SlabLoc

		// clone slabs only:
		size        int64
		regionBytes int32
		nbdDev      *os.File
		nbdCancel   func()
		nbdWait     func() error
	}
)

func (s *Server) getReadFd(slabId uint16) int {
	return int(s.slabFds.Load().find(slabId).read)
}

func (s *Server) getWriteFd(slabId uint16) int {
	return int(s.slabFds.Load().find(slabId).write)
}

func (t *slabFdTable) find(slabId uint16) slabFds {
	if t != nil {
		for _, fds := range *t {
			if fds.id == slabId {
				return fds
			}
		}
	}
	return slabFds{id: slabId, read: -1, write: -1}
}

// call with stateLock
func (s *Server) publishSlabFdsLocked() {
	table := make(slabFdTable, 0, len(s.slabState))
	for id, st := range s.slabState {
		fds := slabFds{id: id, tp: st.tp, read: int32(st.readFd), write: int32(st.writeFd)}
		if st.closing {
			fds.read, fds.write = -1, -1
		}
		table = append(table, fds)
	}
	slices.SortFunc(table, func(a, b slabFds) int { return int(a.id) - int(b.id) })
	s.slabFds.Store(&table)
}

func (s *Server) slabPath(tp string, slabId uint16) string {
	return filepath.Join(s.cfg.CachePath, slabSubdir, fmt.Sprintf("slab%d%s", slabId, tp))
}

func (s *Server) slabDmName(slabId uint16) string {
	return fmt.Sprintf("styx-slab-%d", slabId)
}

func (s *Server) setupKnownSlabs() error {
	locs := []erofs.SlabLoc{
		{SlabId: 0},
		{SlabId: manifestSlabOffset},
	}
	if s.ondemand() {
		locs = append(locs, erofs.SlabLoc{SlabId: imageSlabOffset})
	}
	if err := s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(slabBucket).ForEach(func(k, _ []byte) error {
			locs = append(locs, erofs.SlabLoc{SlabId: slabFromKey(k)})
			return nil
		})
	}); err != nil {
		return err
	}
	return s.setupAllocatedSlabs(locs)
}

func (s *Server) setupAllocatedSlabs(locs []erofs.SlabLoc) error {
	for i, loc := range locs {
		if i == 0 || loc.SlabId != locs[i-1].SlabId {
			if err := s.setupSlab(loc.SlabId); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) setupSlab(slabId uint16) error {
	if s.getReadFd(slabId) >= 0 {
		return nil
	}

	s.serializeSlabOps.Lock()
	defer s.serializeSlabOps.Unlock()

	if err := context.Cause(s.shutdownCtx); err != nil {
		return err
	}

	// recheck under serializeSlabOps
	if s.getReadFd(slabId) >= 0 {
		return nil
	}
	if slabId < manifestSlabOffset && s.ondemand() {
		// FIXME: region bytes config
		if err := s.setupCloneSlab(slabId, slabBytes, 4096); err != nil {
			return fmt.Errorf("error setting up clone slab %d: %w", slabId, err)
		}
	} else if err := s.setupFileSlab(slabId); err != nil {
		return fmt.Errorf("error setting up file slab %d: %w", slabId, err)
	}
	return nil
}

func (s *Server) setupFileSlab(slabId uint16) error {
	s.stateLock.Lock()
	defer s.stateLock.Unlock()
	if _, ok := s.slabState[slabId]; ok {
		return nil
	}

	dataName := s.slabPath("data", slabId)
	if slabId >= imageSlabOffset {
		// image slabs are exposed through loopback so need a fixed size upfront
		if err := ensureRegularFileSize(dataName, slabBytes); err != nil {
			return err
		}
	}
	fd, err := unix.Open(dataName, unix.O_RDWR|unix.O_CREAT, 0o600)
	if err != nil {
		return err
	}

	st := &slabState{tp: typeFileSlab, writeFd: fd, readFd: fd}

	s.slabState[slabId] = st
	// images are flushed immediately after writing, they don't need an async flusher
	if slabId < imageSlabOffset {
		st.flushCh = make(chan erofs.SlabLoc, slabFlushChBufferSize)
		s.startFlusher(slabId, st)
	}
	s.publishSlabFdsLocked()
	log.Println("set up file slab", slabId)
	return nil
}

func (s *Server) teardownFileSlab(st *slabState) error {
	return unix.Close(st.writeFd)
}

func (s *Server) setupCloneSlab(slabId uint16, slabBytes, regionBytes int64) (retErr error) {
	st := &slabState{
		tp:      typeCloneSlab,
		size:    slabBytes,
		readFd:  -1,
		writeFd: -1,
		flushCh: make(chan erofs.SlabLoc, slabFlushChBufferSize),
	}
	ready := make(chan struct{})
	defer func() {
		if retErr == nil {
			return
		}
		log.Printf("error setting up clone slab %d: %v", slabId, retErr)
		log.Print("trying to tear down...")
		if tdErr := s.teardownCloneSlab(slabId, st); tdErr != nil {
			log.Println("tear down:", tdErr)
		} else {
			log.Print("tear down ok")
		}
	}()

	// setup loopback for metadata
	metaPath := s.slabPath("meta", slabId)
	err := ensureRegularFileSize(metaPath, metaBytes)
	if err != nil {
		return fmt.Errorf("create/truncate meta %q: %w", metaPath, err)
	}
	metaLo, err := s.locache.findOrAttach(metaPath)
	if err != nil {
		return fmt.Errorf("losetup meta %q: %w", metaPath, err)
	}

	// setup loopback for data file
	dataPath := s.slabPath("data", slabId)

	// clone slab reads go to backing file
	err = ensureRegularFileSize(dataPath, slabBytes)
	if err != nil {
		return fmt.Errorf("create/truncate data %q: %w", dataPath, err)
	}

	dataLo, err := s.locache.findOrAttach(dataPath)
	if err != nil {
		return fmt.Errorf("losetup data %q: %w", dataPath, err)
	}

	st.readFd, err = unix.Open(dataPath, unix.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("open data %q: %w", dataPath, err)
	}

	// setup nbd
	st.nbdDev, st.nbdCancel, st.nbdWait, err = s.nbdConnect(slabId, ready)
	if err != nil {
		return err
	}

	// setup dm-clone
	clonePath, err := s.setupDmLocked(
		s.slabDmName(slabId),
		0,
		&devmapper.CloneTable{
			Start:       0,
			Length:      uint64(slabBytes),
			MetaDev:     metaLo.Path(),
			DestDev:     dataLo.Path(),
			SourceDev:   st.nbdDev.Name(),
			RegionSize:  uint64(regionBytes),
			NoHydration: true,
		},
	)
	if err != nil {
		return err
	}

	// write fd: clone slab writes go through clone device to mark hydration
	// use O_DIRECT because we don't need an extra layer of block device caching here,
	// we want writes/reads to go to the underlying loopback directly.
	st.writeFd, err = unix.Open(clonePath, unix.O_RDWR|unix.O_DIRECT, 0o600)
	if err != nil {
		return fmt.Errorf("clone open %q: %w", clonePath, err)
	}

	s.stateLock.Lock()
	defer s.stateLock.Unlock()

	s.slabState[slabId] = st
	s.startFlusher(slabId, st)
	s.publishSlabFdsLocked()
	close(ready)

	log.Println("set up on-demand slab", slabId)
	return nil
}

func (s *Server) teardownCloneSlab(slabId uint16, st *slabState) (retErr error) {
	// dm-clone+loopbacks:
	// We can't remove these completely because there are probably references (we're not
	// unmounting everything). We could leave the clones suspended but then even cached reads
	// wouldn't work. So just leave it running and the next process will fix it up.

	// nbd
	if st.nbdDev != nil {
		if err := st.nbdDev.Close(); err != nil {
			retErr = errors.Join(retErr, err)
		}
		st.nbdDev = nil
	}

	if st.nbdCancel != nil {
		st.nbdCancel()
		st.nbdCancel = nil
		if err := st.nbdWait(); err != nil && !errors.Is(err, errServerStopped) {
			log.Printf("error closing nbd loopback on slab %d: %v", slabId, err)
			retErr = errors.Join(retErr, err)
		}
	}

	// write fd
	if st.writeFd >= 0 {
		unix.Close(st.writeFd)
		st.writeFd = -1
	}

	// read fd
	if st.readFd >= 0 {
		unix.Close(st.readFd)
		st.readFd = -1
	}

	return
}

func (s *Server) teardownSlab(slabId uint16, st *slabState) error {
	// stop publishing fd before teardown
	s.stateLock.Lock()
	st.closing = true
	s.publishSlabFdsLocked()
	s.stateLock.Unlock()

	switch st.tp {
	case typeFileSlab:
		return s.teardownFileSlab(st)
	case typeCloneSlab:
		return s.teardownCloneSlab(slabId, st)
	default:
		return errors.New("invalid type")
	}
}

func (s *Server) teardownSlabs() {
	// serialize with slab setup but release stateLock: reads can call markPresent,
	// which needs stateLock
	s.serializeSlabOps.Lock()
	defer s.serializeSlabOps.Unlock()

	s.stateLock.Lock()
	states := maps.Clone(s.slabState)
	s.stateLock.Unlock()

	for slabId, st := range states {
		if err := s.teardownSlab(slabId, st); err != nil {
			log.Printf("error tearing down slab %d: %v", slabId, err)
		}

		s.stateLock.Lock()
		if s.slabState[slabId] == st {
			delete(s.slabState, slabId)
		}
		s.stateLock.Unlock()
	}
}

// see services.udev.packages in module/default.nix
func (s *Server) markForUdev(dev string) func() {
	marker := filepath.Join(udevMarkerDir, filepath.Base(dev))
	_ = os.MkdirAll(filepath.Dir(marker), 0o700)
	if f, err := os.Create(marker); err == nil {
		f.Close()
	} else {
		log.Printf("error creating udev marker %q: %v", marker, err)
	}
	return func() {
		go func() {
			select {
			case <-time.After(10 * time.Second):
			case <-s.shutdownCtx.Done():
			}
			_ = os.Remove(marker)
		}()
	}
}
