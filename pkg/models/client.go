// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// Package models holds the Codis metadata models and the client interface the
// coordinator is accessed through.
//
// The only backend on the etcd line is etcd (pkg/models/etcd). This package
// never imports a concrete coordinator: each component entry builds the
// client (cmd/internal/coordinator) and injects it into the store, the topom
// and the proxy. Tests use the in-memory pkg/models/modelstest client.
package models

type Client interface {
	Create(path string, data []byte) error
	Update(path string, data []byte) error
	Delete(path string) error

	Read(path string, must bool) ([]byte, error)
	List(path string, must bool) ([]string, error)

	Close() error
}

// PrefixReader is an optional, read-only capability: a coordinator may
// implement it to return every direct child under a directory in one scan.
//
// ReadPrefix returns the direct child key -> value map under prefix in a single
// scan. Keys are full child paths (prefix + "/" + name), matching what List
// reports. A nil value means the child key itself does not exist while deeper
// nested keys under it do (for example only group/group-0001/legacy exists and
// group/group-0001 does not): callers must not silently treat such a directory
// as empty. Implementations that do not need this capability simply omit
// ReadPrefix, and callers fall back to List + Read.
type PrefixReader interface {
	ReadPrefix(prefix string) (map[string][]byte, error)
}

// BatchReader is an optional, read-only capability: a coordinator may
// implement it to read a set of exact keys in one batched transaction
// (etcd Txn(OpGet...)).
//
// ReadBatch returns the requested key -> value map. Every key that still
// exists is present in the map, even when its stored value is empty (a nil
// value then means "exists with no bytes"). A key that does not exist is
// simply absent, which is how a caller reproduces the old Read(path, must)
// semantics: presence = the key exists, absence + must = ErrNotExist. Keys are
// read in deterministic order and a failure aborts every remaining batch.
type BatchReader interface {
	ReadBatch(paths []string) (map[string][]byte, error)
}

// BatchWriter is an optional write capability: a coordinator may implement it
// to write a key/value set in batched transactions (etcd Txn(OpPut...)).
//
// The batches are NOT one cross-batch transaction, exactly like the per-key
// Put loop they replace. When batch k fails or its result is unknown (timeout,
// disconnect), every remaining batch is skipped and an explicit error is
// returned; the caller must then keep its local cache untouched and mark every
// key of the operation dirty (or re-read it through a linearizable prefix read)
// so the cache converges to what etcd actually committed. Reconcile before retrying.
type BatchWriter interface {
	UpdateBatch(kvs map[string][]byte) error
}

// LockClient is implemented by coordinators that support the revision-conditioned
// operations required by the persistent topom lock (contract §2).
type LockClient interface {
	Client
	// CreateWithRevision: Txn(Version(key)==0) → Put. succeeded=false when the key exists.
	// createRevision is the key's create_revision on success.
	CreateWithRevision(path string, data []byte) (succeeded bool, createRevision int64, err error)
	// ReadWithRevision: missing key → (nil, 0, 0, 0, nil).
	ReadWithRevision(path string) (data []byte, createRevision, modRevision, lease int64, err error)
	// DeleteByCreateRevision: Txn(CreateRevision(key)==createRevision) → Delete.
	// succeeded=false when the key is missing or has another create_revision.
	DeleteByCreateRevision(path string, createRevision int64) (succeeded bool, err error)
}

// DashboardWriter 将当前持锁期绑定到此 Dashboard 专用的连接。
type DashboardWriter interface {
	BindDashboard(product string, revision int64)
}

type CoordinatorStats struct {
	Requests        uint64 `json:"requests"`
	DurationUS      uint64 `json:"duration_us"`
	Timeouts        uint64 `json:"timeouts"`
	Rejected        uint64 `json:"rejected"`
	UnknownWrites   uint64 `json:"unknown_writes"`
	ConfirmedWrites uint64 `json:"confirmed_writes"`
}

type CoordinatorReporter interface{ CoordinatorStats() *CoordinatorStats }

// OnlineStats 是注册协程的最近观测，剩余寿命按最后一次续约应答估算。
type OnlineStats struct {
	Registered        bool              `json:"registered"`
	LastConfirmedUnix int64             `json:"last_confirmed_unix"`
	LastKeepAliveUnix int64             `json:"last_keepalive_unix"`
	EstimatedTTL      int64             `json:"estimated_ttl_seconds"`
	Retries           uint64            `json:"retries"`
	Repairs           uint64            `json:"repairs"`
	RPC               *CoordinatorStats `json:"rpc,omitempty"`
}

type OnlineReporter interface{ OnlineStats() *OnlineStats }
