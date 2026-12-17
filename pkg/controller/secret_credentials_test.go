/*
Copyright 2026 The Kubernetes Authors.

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

package controller

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/secretcache"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	core "k8s.io/client-go/testing"
	csitranslator "k8s.io/csi-translation-lib"
	"k8s.io/klog/v2"
)

// newTestSecretCache returns the cache NewCSIHandler needs. ttl 0 disables caching.
func newTestSecretCache(client kubernetes.Interface, ttl time.Duration) *secretcache.Cache {
	c, err := secretcache.New(context.Background(), client, ttl, 10)
	if err != nil {
		panic(err)
	}
	return c
}

// recordingAttacher records the value of the Secret key "foo" it receives and returns err.
type recordingAttacher struct {
	seen []string
	err  error
}

func (a *recordingAttacher) Attach(_ context.Context, _ string, _ bool, _ string, _ *csi.VolumeCapability, _, secrets map[string]string) (map[string]string, bool, error) {
	a.seen = append(a.seen, secrets["foo"])
	return nil, false, a.err
}

func (a *recordingAttacher) Detach(_ context.Context, _ string, _ string, secrets map[string]string) error {
	a.seen = append(a.seen, secrets["foo"])
	return a.err
}

type secretTestEnv struct {
	t        *testing.T
	client   *fake.Clientset
	attacher *recordingAttacher
	handler  *csiHandler
	reads    atomic.Int32
}

func newSecretTestEnv(t *testing.T, ttl time.Duration, objects ...runtime.Object) *secretTestEnv {
	volume := pvWithSecret(pv(), "secret")
	// The PV lister is not updated in this test, so the PV must already carry the finalizer.
	volume.Finalizers = []string{GetFinalizerName(testAttacherName)}
	node := csiNode()
	e := &secretTestEnv{t: t, attacher: &recordingAttacher{}}
	e.client = fake.NewSimpleClientset(append(objects, volume, node, va(false, "", nil))...)
	e.client.PrependReactor("get", "secrets", func(core.Action) (bool, runtime.Object, error) {
		e.reads.Add(1)
		return false, nil, nil
	})
	factory := informers.NewSharedInformerFactory(e.client, 0)
	if err := factory.Core().V1().PersistentVolumes().Informer().GetStore().Add(volume); err != nil {
		t.Fatal(err)
	}
	if err := factory.Storage().V1().CSINodes().Informer().GetStore().Add(node); err != nil {
		t.Fatal(err)
	}
	timeout := time.Second
	e.handler = NewCSIHandler(e.client, testAttacherName, e.attacher, nil,
		factory.Core().V1().PersistentVolumes().Lister(),
		factory.Storage().V1().CSINodes().Lister(),
		factory.Storage().V1().VolumeAttachments().Lister(),
		&timeout, true, false, csitranslator.New(), defaultFSType,
		nil, /* no ControllerGetNodeInfo integration */
		nil,
		newTestSecretCache(e.client, ttl)).(*csiHandler)
	return e
}

// run does one attach or detach of the test VolumeAttachment.
func (e *secretTestEnv) run(detach bool) error {
	e.t.Helper()
	attachment, err := e.client.StorageV1().VolumeAttachments().Get(context.Background(), va(false, "", nil).Name, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	if detach {
		_, err = e.handler.csiDetach(context.Background(), attachment)
	} else {
		_, _, err = e.handler.csiAttach(context.Background(), attachment)
	}
	return err
}

func (e *secretTestEnv) rotateSecret(value string) {
	e.t.Helper()
	s := secret()
	s.Data = map[string][]byte{"foo": []byte(value)}
	if _, err := e.client.CoreV1().Secrets(s.Namespace).Update(context.Background(), s, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

func TestSecretReads(t *testing.T) {
	for name, tc := range map[string]struct {
		ttl       time.Duration
		wantReads int32
	}{
		"cache off: every attach and detach reads the Secret": {ttl: 0, wantReads: 6},
		"cache on: one read": {ttl: time.Hour, wantReads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSecretTestEnv(t, tc.ttl, secret())
			for range 3 {
				for _, detach := range []bool{false, true} {
					if err := e.run(detach); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := e.reads.Load(); got != tc.wantReads {
				t.Errorf("Secret reads: got %d, want %d", got, tc.wantReads)
			}
		})
	}
}

func TestCredentialsRefused(t *testing.T) {
	for _, detach := range []bool{false, true} {
		for code, wantRefresh := range map[codes.Code]bool{
			codes.Unauthenticated:   true,
			codes.PermissionDenied:  true,
			codes.Internal:          false,
			codes.InvalidArgument:   false,
			codes.NotFound:          false,
			codes.Unavailable:       false,
			codes.ResourceExhausted: false,
		} {
			name := map[bool]string{false: "attach/", true: "detach/"}[detach] + code.String()
			t.Run(name, func(t *testing.T) {
				e := newSecretTestEnv(t, time.Hour, secret())
				e.attacher.err = status.Error(code, "no")
				if err := e.run(detach); status.Code(err) != code {
					t.Fatalf("first call: got %v, want code %v", err, code)
				}
				e.rotateSecret("new")
				e.attacher.err = nil
				if err := e.run(detach); err != nil {
					t.Fatalf("second call: %v", err)
				}
				want, wantReads := []string{"bar", "bar"}, int32(1)
				if wantRefresh {
					want, wantReads = []string{"bar", "new"}, 2
				}
				if !slices.Equal(e.attacher.seen, want) || e.reads.Load() != wantReads {
					t.Errorf("driver saw %v with %d reads, want %v with %d", e.attacher.seen, e.reads.Load(), want, wantReads)
				}
			})
		}
	}
}

// A missing Secret still fails the operation before the driver is called, and is not cached.
func TestSecretMissingIsNotCached(t *testing.T) {
	for _, detach := range []bool{false, true} {
		e := newSecretTestEnv(t, time.Hour)
		err := e.run(detach)
		if want := `failed to load secret "default/secret": secrets "secret" not found`; err == nil || err.Error() != want {
			t.Fatalf("detach=%v: got error %v, want %q", detach, err, want)
		}
		if len(e.attacher.seen) != 0 {
			t.Errorf("detach=%v: driver was called", detach)
		}
		if _, err := e.client.CoreV1().Secrets("default").Create(context.Background(), secret(), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := e.run(detach); err != nil {
			t.Fatal(err)
		}
		if want := []string{"bar"}; !slices.Equal(e.attacher.seen, want) {
			t.Errorf("detach=%v: driver saw %v, want %v", detach, e.attacher.seen, want)
		}
	}
}

// A PV without a ControllerPublish Secret has nothing to invalidate.
func TestCredentialsRefusedWithoutSecretRef(t *testing.T) {
	e := newSecretTestEnv(t, time.Hour)
	e.handler.invalidateIfRefused(klog.Background(), status.Error(codes.Unauthenticated, "no"), nil, nil)
	creds, err := e.handler.getCredentialsFromPV(context.Background(), &v1.CSIPersistentVolumeSource{})
	if creds != nil || err != nil || e.reads.Load() != 0 {
		t.Errorf("got %v, %v, %d reads", creds, err, e.reads.Load())
	}
}
