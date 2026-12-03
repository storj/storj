// Copyright (C) 2018 Storj Labs, Inc.
// See LICENSE for copying information.

package satellitedb

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	"storj.io/common/identity"
	"storj.io/common/storj"
	"storj.io/storj/satellite/satellitedb/dbx"
)

type peerIdentities struct {
	db *satelliteDB
}

// Set adds a peer identity entry.
func (idents *peerIdentities) Set(ctx context.Context, nodeID storj.NodeID, ident *identity.PeerIdentity) (err error) {
	defer mon.Task()(&ctx)(&err)

	if ident == nil {
		return Error.New("identitiy is nil")
	}

	err = idents.db.WithTx(ctx, func(ctx context.Context, tx *dbx.Tx) (err error) {
		serial, err := tx.Get_PeerIdentity_LeafSerialNumber_By_NodeId(ctx, dbx.PeerIdentity_NodeId(nodeID.Bytes()))
		if errors.Is(err, sql.ErrNoRows) {
			return tx.CreateNoReturn_PeerIdentity(ctx,
				dbx.PeerIdentity_NodeId(nodeID.Bytes()),
				dbx.PeerIdentity_LeafSerialNumber(ident.Leaf.SerialNumber.Bytes()),
				dbx.PeerIdentity_Chain(identity.EncodePeerIdentity(ident)),
			)
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(serial.LeafSerialNumber, ident.Leaf.SerialNumber.Bytes()) {
			return tx.UpdateNoReturn_PeerIdentity_By_NodeId(ctx,
				dbx.PeerIdentity_NodeId(nodeID.Bytes()),
				dbx.PeerIdentity_Update_Fields{
					LeafSerialNumber: dbx.PeerIdentity_LeafSerialNumber(ident.Leaf.SerialNumber.Bytes()),
					Chain:            dbx.PeerIdentity_Chain(identity.EncodePeerIdentity(ident)),
				},
			)
		}
		return nil
	})
	return Error.Wrap(err)
}

// Get gets the peer identity based on the certificate's nodeID.
func (idents *peerIdentities) Get(ctx context.Context, nodeID storj.NodeID) (_ *identity.PeerIdentity, err error) {
	defer mon.Task()(&ctx)(&err)
	dbxIdent, err := idents.db.Get_PeerIdentity_By_NodeId(ctx, dbx.PeerIdentity_NodeId(nodeID.Bytes()))
	if err != nil {
		return nil, Error.Wrap(err)
	}
	if dbxIdent == nil {
		return nil, Error.New("missing node id: %v", nodeID)
	}

	ident, err := identity.DecodePeerIdentity(ctx, dbxIdent.Chain)
	return ident, Error.Wrap(err)
}

// BatchGet gets the peer idenities based on the certificate's nodeID.
func (idents *peerIdentities) BatchGet(ctx context.Context, nodeIDs storj.NodeIDList) (peerIdents []*identity.PeerIdentity, err error) {
	defer mon.Task()(&ctx)(&err)
	if len(nodeIDs) == 0 {
		return nil, nil
	}

	rows, err := idents.db.All_PeerIdentity_Chain_By_NodeId_In(ctx, nodeIDs.Bytes())
	if err != nil {
		return nil, Error.Wrap(err)
	}

	for _, row := range rows {
		ident, err := identity.DecodePeerIdentity(ctx, row.Chain)
		if err != nil {
			return nil, Error.Wrap(err)
		}
		peerIdents = append(peerIdents, ident)
	}
	return peerIdents, nil
}
