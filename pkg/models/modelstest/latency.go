// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package modelstest

import (
	"time"

	"github.com/CodisLabs/codis/pkg/models"
)

// defaultBatchOpsPerTransaction mirrors the etcd client's op cap, so the number
// of transactions charged by LatencyClient matches the real backend's split.
const defaultBatchOpsPerTransaction = 128

// LatencyClient charges Delay for every coordinator round trip and keeps every
// optional capability, so a Store built on it takes the fastest (prefix scan /
// batched transaction) path. Use it to separate the etcd phase of a benchmark
// from the local work: the same benchmark on the bare client measures the local
// work alone.
//
// It must wrap a client that implements PrefixReader, BatchReader and
// BatchWriter (this package's Client does). The lock methods of LockClient are
// intentionally not promoted: these wrappers are for Store-level benchmarks.
type LatencyClient struct {
	models.Client
	Delay time.Duration
}

func (c *LatencyClient) roundTrip() { time.Sleep(c.Delay) }

func (c *LatencyClient) Create(path string, data []byte) error {
	c.roundTrip()
	return c.Client.Create(path, data)
}

func (c *LatencyClient) Update(path string, data []byte) error {
	c.roundTrip()
	return c.Client.Update(path, data)
}

func (c *LatencyClient) Delete(path string) error {
	c.roundTrip()
	return c.Client.Delete(path)
}

func (c *LatencyClient) Read(path string, must bool) ([]byte, error) {
	c.roundTrip()
	return c.Client.Read(path, must)
}

func (c *LatencyClient) List(path string, must bool) ([]string, error) {
	c.roundTrip()
	return c.Client.List(path, must)
}

func (c *LatencyClient) ReadPrefix(prefix string) (map[string][]byte, error) {
	c.roundTrip()
	return c.Client.(models.PrefixReader).ReadPrefix(prefix)
}

func (c *LatencyClient) ReadBatch(paths []string) (map[string][]byte, error) {
	c.roundTrip()
	return c.Client.(models.BatchReader).ReadBatch(paths)
}

// UpdateBatch charges one round trip per generated transaction, matching the
// etcd client's ceil(len(kvs) / 128) split.
func (c *LatencyClient) UpdateBatch(kvs map[string][]byte) error {
	batches := (len(kvs) + defaultBatchOpsPerTransaction - 1) / defaultBatchOpsPerTransaction
	time.Sleep(time.Duration(batches) * c.Delay)
	return c.Client.(models.BatchWriter).UpdateBatch(kvs)
}

// SerialLatencyClient charges Delay for every single-key call and hides the
// optional batch and prefix capabilities, modelling a coordinator without the
// S1 batch primitives: every key costs one round trip.
type SerialLatencyClient struct {
	models.Client
	Delay time.Duration
}

func (c *SerialLatencyClient) Read(path string, must bool) ([]byte, error) {
	time.Sleep(c.Delay)
	return c.Client.Read(path, must)
}

func (c *SerialLatencyClient) Update(path string, data []byte) error {
	time.Sleep(c.Delay)
	return c.Client.Update(path, data)
}

func (c *SerialLatencyClient) List(path string, must bool) ([]string, error) {
	time.Sleep(c.Delay)
	return c.Client.List(path, must)
}
