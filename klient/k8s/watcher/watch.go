/*
Copyright 2022 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package watcher

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	klog "k8s.io/klog/v2"
	cr "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/e2e-framework/klient/k8s"
)

// EventHandlerFuncs is an adaptor to let you easily specify as many or
// as few of functions to invoke while getting notification from watcher
type EventHandlerFuncs struct {
	addFunc     func(obj interface{})
	updateFunc  func(newObj interface{})
	deleteFunc  func(obj interface{})
	watcher     watch.Interface
	ListOptions *cr.ListOptions
	K8sObject   k8s.ObjectList
	Cfg         *rest.Config
}

// EventHandler can handle notifications for events that happen to a resource.
// Start will be waiting for the events notification which is responsible
// for invoking the registered user defined functions.
// Stop used to stop the watcher.
type EventHandler interface {
	Start(ctx context.Context)
	Stop()
}

// Start triggers the registered methods based on the event received for
// particular k8s resources
func (e *EventHandlerFuncs) Start(ctx context.Context) error {
	// check if context is valid and that it has not been cancelled.
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if e.Cfg == nil {
		return errors.New("the watch feature is not supported without rest.Config")
	}

	cl, err := cr.NewWithWatch(e.Cfg, cr.Options{})
	if err != nil {
		return err
	}

	w, err := cl.Watch(ctx, e.K8sObject, e.ListOptions)
	if err != nil {
		return err
	}

	// set watcher object
	e.watcher = w

	go func() {
		defer w.Stop()
		e.handleEvents(ctx, w.ResultChan())
	}()

	return nil
}

// handleEvents dispatches events to the registered functions until the
// context is done or the result channel is closed, which happens when the
// watch is stopped or ends on the server side.
func (e *EventHandlerFuncs) handleEvents(ctx context.Context, events <-chan watch.Event) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			switch event.Type {
			case watch.Added:
				if e.addFunc != nil {
					e.addFunc(event.Object)
				}
			case watch.Modified:
				if e.updateFunc != nil {
					e.updateFunc(event.Object)
				}
			case watch.Deleted:
				if e.deleteFunc != nil {
					e.deleteFunc(event.Object)
				}
			}
		}
	}
}

// Stop triggers stopping a particular k8s watch resources
func (e *EventHandlerFuncs) Stop() {
	e.watcher.Stop()
}

// WithAddFunc used to set action on create event
func (e *EventHandlerFuncs) WithAddFunc(addfn func(obj interface{})) *EventHandlerFuncs {
	e.addFunc = addfn
	return e
}

// WithUpdateFunc sets action for any update events
func (e *EventHandlerFuncs) WithUpdateFunc(updatefn func(updated interface{})) *EventHandlerFuncs {
	e.updateFunc = updatefn
	return e
}

// WithDeleteFunc sets action for delete events
func (e *EventHandlerFuncs) WithDeleteFunc(deletefn func(obj interface{})) *EventHandlerFuncs {
	e.deleteFunc = deletefn
	return e
}

func init() {
	log.SetLogger(klog.NewKlogr())
}
