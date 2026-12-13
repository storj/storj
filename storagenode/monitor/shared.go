// Copyright (C) 2024 Storj Labs, Inc.
// See LICENSE for copying information.

package monitor

import (
	"context"
	"os"

	"go.uber.org/zap"

	"storj.io/storj/storagenode/blobstore"
	"storj.io/storj/storagenode/blobstore/filestore"
)

// HashStoreBackend is an interface describing the methods needed by SharedDisk
// to correctly compute the space usage of the hash store.
type HashStoreBackend interface {
	SpaceUsage() SpaceUsage
	LogsPath() string
}

// SpaceUsage describes the amount of space used by a PieceBackend.
type SpaceUsage struct {
	UsedTotal       int64 // total space used including metadata and unreferenced data
	UsedForPieces   int64 // total space used by live pieces
	UsedForTrash    int64 // total space used by trash pieces
	UsedForMetadata int64 // total space used by metadata (hash tables and stuff)
	UsedReclaimable int64 // space used that can be reclaimed (e.g., unreferenced data)
	Reserved        int64 // space that should always be free (for example: for temp files during compaction)
}

// StorageStatus contains information about the disk store is using.
type StorageStatus struct {
	// DiskTotal is the actual disk size (not just the allocated disk space), in bytes.
	DiskTotal int64
	DiskUsed  int64
	// DiskFree is the actual amount of free space on the whole disk, not just allocated disk space, in bytes.
	DiskFree int64
}

// DiskSpaceInfo is an interface for querying available disk space.
type DiskSpaceInfo interface {
	AvailableSpace(ctx context.Context) (blobstore.DiskInfo, error)
}

// PieceStoreSpaceUsage is an interface describing the methods needed by SharedDisk
// to correctly compute the space usage of the piece store.
type PieceStoreSpaceUsage interface {
	StorageStatus(ctx context.Context) (StorageStatus, error)
	SpaceUsedForPieces(ctx context.Context) (piecesTotal int64, piecesContentSize int64, err error)
	SpaceUsedForTrash(ctx context.Context) (int64, error)
	SpaceUsedForPiecesAndTrash(ctx context.Context) (int64, error)
}

// SharedDisk is the default way to check disk space (using usage-space walker).
type SharedDisk struct {
	store               PieceStoreSpaceUsage
	hashStore           HashStoreBackend
	allocatedDiskSpace  int64 // safety-checked; may be reduced by PreFlightCheck to fit available disk
	configuredDiskSpace int64 // user-configured value; never modified after construction
	log                 *zap.Logger
	minimumDiskSpace    int64
	dir                 DiskSpaceInfo
}

var _ SpaceReport = (*SharedDisk)(nil)

// NewSharedDisk creates a new SharedDisk.
func NewSharedDisk(ctx context.Context, log *zap.Logger, store PieceStoreSpaceUsage, hashStore HashStoreBackend, minimumDiskSpace, allocatedDiskSpace int64) (*SharedDisk, error) {
	logsPath := hashStore.LogsPath()
	if logsPath != "" {
		if err := os.MkdirAll(logsPath, 0755); err != nil {
			return nil, Error.Wrap(err)
		}
	}
	s := &SharedDisk{
		log:                 log,
		dir:                 filestore.NewDirSpaceInfo(logsPath),
		store:               store,
		hashStore:           hashStore,
		allocatedDiskSpace:  allocatedDiskSpace,
		configuredDiskSpace: allocatedDiskSpace,
		minimumDiskSpace:    minimumDiskSpace,
	}
	return s, s.PreFlightCheck(ctx)
}

// PreFlightCheck checks if the disk is ready to use.
func (s *SharedDisk) PreFlightCheck(ctx context.Context) error {
	var freeDiskSpace int64
	var totalUsed int64

	if s.store != nil {
		// get the disk space details
		// The returned path ends in a slash only if it represents a root directory, such as "/" on Unix or `C:\` on Windows.
		storageStatus, err := s.store.StorageStatus(ctx)
		if err != nil {
			return Error.Wrap(err)
		}
		freeDiskSpace = storageStatus.DiskFree

		blobUsed, err := s.store.SpaceUsedForPiecesAndTrash(ctx)
		if err != nil {
			return Error.Wrap(err)
		}
		totalUsed = blobUsed
	} else {
		as, err := s.dir.AvailableSpace(ctx)
		if err != nil {
			return Error.Wrap(err)
		}
		freeDiskSpace = as.AvailableSpace
	}

	// include hashstore usage in totalUsed, as the disk may be primarily
	// occupied by hashstore data (not just blobstore pieces/trash).
	hashUsage := s.hashStore.SpaceUsage()
	totalUsed += hashUsage.UsedTotal

	// check your hard drive is big enough
	// first time setup as a piece node server
	if totalUsed == 0 && freeDiskSpace < s.allocatedDiskSpace {
		s.allocatedDiskSpace = freeDiskSpace
		s.log.Warn("Disk space is less than requested. Allocated space is", zap.Int64("bytes", s.allocatedDiskSpace))
	}

	// on restarting the Piece node server, assuming already been working as a node
	// used above the allocated space, user changed the allocation space setting
	// before restarting
	if totalUsed >= s.allocatedDiskSpace {
		s.log.Warn("Used more space than allocated. Allocated space is", zap.Int64("bytes", s.allocatedDiskSpace))
	}

	// the available disk space is less than remaining allocated space,
	// due to change of setting before restarting
	if freeDiskSpace < s.allocatedDiskSpace-totalUsed {
		s.allocatedDiskSpace = freeDiskSpace + totalUsed
		s.log.Warn("Disk space is less than requested. Allocated space is", zap.Int64("bytes", s.allocatedDiskSpace))
	}

	// Ensure the disk is at least 500GB in size, which is our current minimum required to be an operator
	if s.allocatedDiskSpace < s.minimumDiskSpace {
		s.log.Error("Total disk space is less than required minimum", zap.Int64("bytes", s.minimumDiskSpace))
		return Error.New("disk space requirement not met")
	}
	return nil
}

// DiskSpace returns consolidated disk space state info.
func (s *SharedDisk) DiskSpace(ctx context.Context) (_ DiskSpace, err error) {
	defer mon.Task()(&ctx)(&err)

	var usedForPieces, usedForTrash int64
	var storageStatus StorageStatus

	if s.store != nil {
		usedForPieces, _, err = s.store.SpaceUsedForPieces(ctx)
		if err != nil {
			return DiskSpace{}, Error.Wrap(err)
		}
		usedForTrash, err = s.store.SpaceUsedForTrash(ctx)
		if err != nil {
			return DiskSpace{}, Error.Wrap(err)
		}
		storageStatus, err = s.store.StorageStatus(ctx)
		if err != nil {
			return DiskSpace{}, Error.Wrap(err)
		}
	}

	// the hashstore logs may live on a different disk than the legacy piece store.
	logs, logsErr := s.dir.AvailableSpace(ctx)
	if logsErr != nil {
		s.log.Warn("unable to get logs disk space", zap.Error(logsErr), zap.String("dir", s.hashStore.LogsPath()))
	} else if s.store == nil {
		storageStatus = StorageStatus{
			DiskTotal: logs.TotalSpace,
			DiskFree:  logs.AvailableSpace,
		}
	}

	hashSpaceUsage := s.hashStore.SpaceUsage()

	overused := int64(0)

	// allocated is what we report to the user — always the configured value (capped to
	// actual disk size so we don't claim more than the hardware holds).
	allocated := s.configuredDiskSpace
	if isLowerThanAllocated(storageStatus.DiskTotal, allocated) {
		allocated = storageStatus.DiskTotal
	}

	// effective is the safety-checked allocation used to compute available space;
	// it may be lower than configured if PreFlightCheck found the disk was tight.
	effective := s.allocatedDiskSpace
	if isLowerThanAllocated(storageStatus.DiskTotal, effective) {
		effective = storageStatus.DiskTotal
	}

	available := effective - (usedForPieces + usedForTrash) - hashSpaceUsage.UsedTotal - hashSpaceUsage.Reserved
	if available < 0 {
		overused = -available
		available = 0
	}
	// The legacy piece store can't use more than is free on its disk.
	if s.store != nil {
		available = min(available, max(storageStatus.DiskFree, 0))
	}
	// The reserved space has to stay free on the logs disk too. The
	// calculation above only sees this node's own usage, so anything else
	// writing to the same disk (e.g. a second node) can consume the reserve
	// without it being noticed. When that happens, the disk fills up to the
	// satellite's minimum free space and compactions fail because they don't
	// have enough room to rewrite logs.
	if logsErr == nil {
		available = min(available, max(logs.AvailableSpace-hashSpaceUsage.Reserved, 0))
	}

	diskSpace := DiskSpace{
		Total:           storageStatus.DiskTotal,
		Allocated:       allocated,
		Effective:       effective,
		UsedForPieces:   usedForPieces + hashSpaceUsage.UsedForPieces,
		UsedForTrash:    usedForTrash + hashSpaceUsage.UsedForTrash,
		Free:            storageStatus.DiskFree,
		Available:       available,
		Overused:        overused,
		Used:            usedForPieces + usedForTrash + hashSpaceUsage.UsedTotal,
		UsedReclaimable: hashSpaceUsage.UsedReclaimable,
		Reserved:        hashSpaceUsage.Reserved,
	}

	mon.IntVal("allocated_space").Observe(diskSpace.Allocated)
	mon.IntVal("used_space").Observe(diskSpace.Used)
	mon.IntVal("available_space").Observe(diskSpace.Available)
	mon.IntVal("reserved_space").Observe(diskSpace.Reserved)

	return diskSpace, nil
}
