// Copyright (C) 2022 Storj Labs, Inc.
// See LICENSE for copying information.

package bloomfilter

import (
	"archive/zip"
	"context"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/zeebo/errs"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"

	"storj.io/common/pb"
	"storj.io/common/storj"
	"storj.io/common/sync2"
	"storj.io/storj/satellite/internalpb"
	"storj.io/uplink"
)

// LATEST is the name of the file that contains the most recently completed bloomfilter generation prefix.
const LATEST = "LATEST"

// Upload is used to upload bloom filters to specified bucket.
type Upload struct {
	log    *zap.Logger
	config Config
}

// NewUpload creates new upload for bloom filters.
func NewUpload(log *zap.Logger, config Config) *Upload {
	return &Upload{
		log:    log,
		config: config,
	}
}

// CheckConfig check configuration values.
func (bfu *Upload) CheckConfig() error {
	switch {
	case bfu.config.AccessGrant == "":
		return errs.New("Access Grant is not set")
	case bfu.config.Bucket == "":
		return errs.New("Bucket is not set")
	case bfu.config.Shard < -1:
		return errs.New("Shard %d is not a shard number or -1 for all shards", bfu.config.Shard)
	case bfu.config.Shard >= bfu.config.ShardCount:
		return errs.New("Shard %d is out of range for ShardCount %d", bfu.config.Shard, bfu.config.ShardCount)
	case bfu.config.Shard >= 0 && bfu.config.ShardCount > 1 && bfu.config.UploadPrefix == "":
		// Otherwise LATEST would point at a fresh prefix holding only this
		// shard, abandoning the other shards of the generation.
		return errs.New("UploadPrefix is required when running a single shard")
	}
	return nil
}

// UploadBloomFilters stores a zipfile with multiple bloom filters in a bucket
// under prefix. checkEmpty aborts when the prefix already contains objects;
// it is skipped for subsequent shards, which share the prefix.
func (bfu *Upload) UploadBloomFilters(ctx context.Context, creationDate time.Time, retainInfos MinimalRetainInfoMap, prefix string, shard int, checkEmpty bool) (err error) {
	defer mon.Task()(&ctx)(&err)

	if retainInfos.IsEmpty() {
		return nil
	}

	expirationTime := time.Now().Add(bfu.config.ExpireIn)

	accessGrant, err := uplink.ParseAccess(bfu.config.AccessGrant)
	if err != nil {
		return err
	}

	project, err := uplink.OpenProject(ctx, accessGrant)
	if err != nil {
		return err
	}
	defer func() {
		// do cleanup in case of any error while uploading bloom filters
		if err != nil {
			// TODO should we drop whole bucket if cleanup will fail
			err = errs.Combine(err, bfu.cleanup(ctx, project, prefix, shard))
		}
		err = errs.Combine(err, project.Close())
	}()

	_, err = project.EnsureBucket(ctx, bfu.config.Bucket)
	if err != nil {
		return err
	}

	if checkEmpty {
		// TODO move it before segment loop is started
		o := uplink.ListObjectsOptions{
			Prefix: prefix + "/",
		}
		iterator := project.ListObjects(ctx, bfu.config.Bucket, &o)
		for iterator.Next() {
			if iterator.Item().IsPrefix {
				continue
			}

			bfu.log.Warn("target bucket was not empty, stop operation and wait for next execution", zap.String("bucket", bfu.config.Bucket))
			return nil
		}
	}

	var limiter *sync2.Limiter
	if l := bfu.config.UploadPackConcurrency; l <= 0 {
		limiter = sync2.NewLimiter(1)
	} else {
		limiter = sync2.NewLimiter(l)
	}

	rangeCtx, rangeCancel := context.WithCancelCause(ctx)
	defer rangeCancel(nil)

	infos := make([]packEntry, 0, bfu.config.ZipBatchSize)
	batchNumber := 0
	retainInfos.Range(func(nodeID storj.NodeID, info *RetainInfo) bool {
		if rerr := rangeCtx.Err(); rerr != nil {
			err = rerr
			return false
		}

		infos = append(infos, packEntry{nodeID: nodeID, info: info})

		if len(infos) == bfu.config.ZipBatchSize {
			bNum := batchNumber
			batchNumber++

			batch := infos
			infos = make([]packEntry, 0, bfu.config.ZipBatchSize)
			return limiter.Go(rangeCtx, func() {
				err := bfu.uploadPack(rangeCtx, project, prefix, shard, bNum, creationDate, expirationTime, batch)
				if err != nil {
					rangeCancel(err)
					return
				}
			})
		}

		return true
	})

	limiter.Wait()
	if err != nil {
		return err
	}

	// upload rest of infos if any
	if err := bfu.uploadPack(ctx, project, prefix, shard, batchNumber, creationDate, expirationTime, infos); err != nil {
		return err
	}

	// update LATEST file
	upload, err := project.UploadObject(ctx, bfu.config.Bucket, LATEST, nil)
	if err != nil {
		return err
	}
	_, err = upload.Write([]byte(prefix))
	if err != nil {
		return err
	}

	return upload.Commit()
}

// zipPrefix returns the object name prefix used for a shard's zips.
func zipPrefix(shard int) string { return "bloomfilters-" + strconv.Itoa(shard) + "-" }

// packEntry is a bloom filter waiting to be packed into a zip.
type packEntry struct {
	nodeID storj.NodeID
	info   *RetainInfo
}

// uploadPack uploads single zip pack with multiple bloom filters.
func (bfu *Upload) uploadPack(ctx context.Context, project *uplink.Project, prefix string, shard, batchNumber int, creationDate, expirationTime time.Time, infos []packEntry) (err error) {
	defer mon.Task()(&ctx)(&err)

	if len(infos) == 0 {
		return nil
	}

	upload, err := project.UploadObject(ctx, bfu.config.Bucket, prefix+"/"+zipPrefix(shard)+strconv.Itoa(batchNumber)+".zip", &uplink.UploadOptions{
		Expires: expirationTime,
	})
	if err != nil {
		return err
	}

	zipWriter := zip.NewWriter(upload)
	defer func() {
		err = errs.Combine(err, zipWriter.Close())
		if err != nil {
			err = errs.Combine(err, upload.Abort())
		} else {
			err = upload.Commit()
		}
	}()

	for _, entry := range infos {
		writer, err := zipWriter.Create(entry.nodeID.String())
		if err != nil {
			return err
		}

		if err := writeRetainInfo(writer, creationDate, entry.nodeID, entry.info); err != nil {
			return err
		}
	}

	return nil
}

// retainInfoFilterField is the field number of filter in
// satellite/internalpb/gc.proto RetainInfo.
const retainInfoFilterField = 2

// writeRetainInfo writes info as an encoded internalpb.RetainInfo, streaming
// the filter from its table. Copying it through Filter.Bytes and pb.Marshal
// made two short-lived copies of every filter, which let the heap grow to about
// twice the size of the generation before the garbage collector caught up.
func writeRetainInfo(w io.Writer, creationDate time.Time, nodeID storj.NodeID, info *RetainInfo) error {
	// protobuf decoders accept fields in any order, so the filter goes last
	header, err := pb.Marshal(&internalpb.RetainInfo{
		// because bloom filters should be created from immutable database
		// snapshot we are using latest segment creation date
		CreationDate:  creationDate,
		PieceCount:    int64(info.Count),
		StorageNodeId: nodeID,
	})
	if err != nil {
		return err
	}
	header = protowire.AppendTag(header, retainInfoFilterField, protowire.BytesType)
	header = protowire.AppendVarint(header, uint64(info.Filter.Size()))

	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err = info.Filter.WriteTo(w)
	return err
}

// cleanup moves this shard's objects from root location to unique prefix. Objects
// will be deleted automatically when expires. Other shards share the prefix and
// must be left alone.
func (bfu *Upload) cleanup(ctx context.Context, project *uplink.Project, prefix string, shard int) (err error) {
	defer mon.Task()(&ctx)(&err)

	errPrefix := "upload-error-" + time.Now().Format(time.RFC3339)
	shardPrefix := prefix + "/" + zipPrefix(shard)
	o := uplink.ListObjectsOptions{
		Prefix: prefix + "/",
	}
	iterator := project.ListObjects(ctx, bfu.config.Bucket, &o)

	for iterator.Next() {
		item := iterator.Item()
		if item.IsPrefix || !strings.HasPrefix(item.Key, shardPrefix) {
			continue
		}

		err := project.MoveObject(ctx, bfu.config.Bucket, item.Key, bfu.config.Bucket, prefix+"/"+errPrefix+"/"+item.Key, nil)
		if err != nil {
			return err
		}
	}

	return iterator.Err()
}
