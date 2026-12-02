package tmpbbs

import (
	"container/list"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/mmb/tmpbbs/internal/tmpbbs/proto"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/keepalive"
)

type pullPeer struct {
	client       proto.PostSyncClient
	logger       *slog.Logger
	postStore    *PostStore
	lastIDSynced string
	rootID       string
	interval     time.Duration
	maxResults   int32
}

const minClientTimeout = 15 * time.Second

// errTrustedCAParsing is caused by failure to parse any trusted CA
// certificates from a PEM file.
var errTrustedCAParsing = errors.New("error parsing trusted CA certificates")

// StartPullPeers creates a pullPeer for each peer address, adds them to an
// errgroup and starts syncing. It calculates a time to wait before starting
// for each peer so they run staggered.
func StartPullPeers(ctx context.Context, addresses []string, trustedCAPath string, interval time.Duration,
	postStore *PostStore, group *errgroup.Group,
) error {
	var caCertPool *x509.CertPool

	if trustedCAPath != "" {
		pemCerts, err := os.ReadFile(trustedCAPath)
		if err != nil {
			return err
		}

		caCertPool = x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(pemCerts) {
			return fmt.Errorf("%w: %s", errTrustedCAParsing, trustedCAPath)
		}
	}

	var waitBetween time.Duration
	if len(addresses) > 0 {
		waitBetween = interval / time.Duration(len(addresses))
	}

	peers := make([]*pullPeer, 0, len(addresses))
	for _, address := range addresses {
		peer, err := newPullPeer(address, caCertPool, interval, postStore)
		if err != nil {
			return err
		}

		peers = append(peers, peer)
	}

	for index, peer := range peers {
		group.Go(func() error {
			peer.run(ctx, time.Duration(index)*waitBetween)

			return nil
		})
	}

	return nil
}

func newPullPeer(address string, caCertPool *x509.CertPool, interval time.Duration,
	postStore *PostStore,
) (*pullPeer, error) {
	var creds credentials.TransportCredentials

	logger := slog.Default().With("serverAddress", address)

	address, useTLS := strings.CutPrefix(address, "tls://")
	if useTLS {
		tlsConfig := tls.Config{RootCAs: caCertPool}
		if caCertPool == nil {
			tlsConfig.InsecureSkipVerify = true // #nosec G402 -- if no trusted CAs, allow self-signed

			logger.Warn("peer server certificate verification disabled, use --tls-trusted-ca to verify")
		}

		creds = credentials.NewTLS(&tlsConfig)
	} else {
		creds = insecure.NewCredentials()
	}

	clientConn, err := grpc.NewClient(address,
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                grpcKeepAliveTime,
			Timeout:             grpcKeepAliveTimeout,
			PermitWithoutStream: true,
		}),
		grpc.WithTransportCredentials(creds),
	)
	if err != nil {
		return nil, err
	}

	return &pullPeer{
		client:     proto.NewPostSyncClient(clientConn),
		interval:   interval,
		logger:     logger,
		maxResults: maxMaxResults,
		postStore:  postStore,
	}, nil
}

func (pp *pullPeer) catchUp(ctx context.Context) {
	pp.checkRootID(ctx)

	for pp.sync(ctx) >= int(pp.maxResults) {
		continue
	}
}

// checkRootID clears the last synced ID if the peer's root ID has changed.
// This will cause a resync from the peer's root.
func (pp *pullPeer) checkRootID(ctx context.Context) {
	if pp.rootID == "" {
		return
	}

	clientCtx, cancel := context.WithTimeout(ctx, max(pp.interval-5*time.Second, minClientTimeout))
	defer cancel()

	response, err := pp.client.Get(clientCtx, &proto.PostSyncRequest{Id: "", MaxResults: 1}, grpc.UseCompressor(gzip.Name))
	if err != nil {
		pp.logger.ErrorContext(clientCtx, "peer root ID check failed", "error", err)

		return
	}

	if posts := response.GetPosts(); len(posts) > 0 && posts[0].GetId() != pp.rootID {
		pp.lastIDSynced = ""
		pp.logger.WarnContext(clientCtx, "peer root changed", "oldRootID", pp.rootID, "newRootID", posts[0].GetId())
	}
}

func (pp *pullPeer) run(ctx context.Context, initialWait time.Duration) {
	defer pp.logger.InfoContext(ctx, "stopped pulling peer")

	pp.catchUp(ctx)

	select {
	case <-ctx.Done():
		return
	case <-time.After(initialWait):
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pp.interval):
			if ctx.Err() != nil {
				return
			}
		}

		pp.catchUp(ctx)
	}
}

func (pp *pullPeer) sync(ctx context.Context) int {
	clientCtx, cancel := context.WithTimeout(ctx, max(pp.interval-5*time.Second, minClientTimeout))
	defer cancel()

	response, err := pp.client.Get(clientCtx, &proto.PostSyncRequest{Id: pp.lastIDSynced, MaxResults: pp.maxResults},
		grpc.UseCompressor(gzip.Name))
	if err != nil {
		pp.logger.ErrorContext(ctx, "peer sync failed", "error", err)

		return 0
	}

	protoPosts := response.GetPosts()
	pp.logger.InfoContext(ctx, "received response to peer sync request", "lastIDSynced", pp.lastIDSynced, "numPosts",
		len(protoPosts))

	for _, protoPost := range protoPosts {
		// Root post of peer
		if protoPost.GetParentId() == "" {
			pp.rootID = protoPost.GetId()
			pp.lastIDSynced = protoPost.GetId()

			continue
		}

		postTime := protoPost.GetTime().AsTime()
		if now := time.Now(); postTime.After(now) {
			postTime = now
		}

		peerPost := &post{
			Author:       protoPost.GetAuthor(),
			Body:         protoPost.GetBody(),
			id:           protoPost.GetId(),
			lastActivity: postTime,
			Replies:      list.New(),
			superuser:    protoPost.GetSuperuser(),
			Time:         postTime,
			Title:        protoPost.GetTitle(),
			Tripcode:     protoPost.GetTripcode(),
		}
		parentID := protoPost.GetParentId()
		// If the parent is the peer's root, add it to our root
		if parentID == pp.rootID {
			parentID = pp.postStore.rootPost.id
		}

		if errors.Is(pp.postStore.put(peerPost, parentID), errParentNotFound) {
			// We don't have the parent, start a resync from the peer root.
			pp.lastIDSynced = ""
			pp.logger.WarnContext(ctx, "resync from root", "missingParentID", protoPost.GetParentId())

			return 0
		}

		pp.lastIDSynced = protoPost.GetId()
	}

	return len(protoPosts)
}
