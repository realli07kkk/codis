// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package sync2

import "sync"

type Future struct {
	sync.Mutex
	wait sync.WaitGroup
	vmap map[string]any
}

func (f *Future) lazyInit() {
	if f.vmap == nil {
		f.vmap = make(map[string]any)
	}
}

func (f *Future) Add() {
	f.wait.Add(1)
}

func (f *Future) Done(key string, val any) {
	f.Lock()
	defer f.Unlock()
	f.lazyInit()
	f.vmap[key] = val
	f.wait.Done()
}

func (f *Future) Wait() map[string]any {
	f.wait.Wait()
	f.Lock()
	defer f.Unlock()
	f.lazyInit()
	return f.vmap
}

// Then 在采集结果就绪后执行发布。返回值的 Wait 也会等待发布结束。
// 回调只能读取结果，不能修改原 Future 的映射。
func (f *Future) Then(publish func(map[string]any)) *Future {
	next := &Future{}
	next.wait.Go(func() {
		values := f.Wait()
		publish(values)
		next.vmap = values
	})
	return next
}
