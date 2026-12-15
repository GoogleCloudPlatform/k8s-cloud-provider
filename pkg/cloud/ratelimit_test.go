/*
Copyright 2018 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cloud

import (
	"context"
	"errors"
	"testing"
	"time"
)

type FakeAcceptor struct{ accept func() }

func (f *FakeAcceptor) Accept() {
	f.accept()
}

type fakeWaiterAcceptor struct {
	acceptCalled bool
	waitCalled   bool
	wait         func(ctx context.Context) error
}

func (f *fakeWaiterAcceptor) Accept() {
	f.acceptCalled = true
}

func (f *fakeWaiterAcceptor) Wait(ctx context.Context) error {
	f.waitCalled = true
	return f.wait(ctx)
}

func TestAcceptRateLimiter(t *testing.T) {
	t.Parallel()

	fa := &FakeAcceptor{accept: func() {}}
	arl := &AcceptRateLimiter{fa}
	err := arl.Accept(context.Background(), nil)
	if err != nil {
		t.Errorf("AcceptRateLimiter.Accept() = %v, want nil", err)
	}

	// Use context that has been cancelled and expect a context error returned.
	ctxCancelled, cancelled := context.WithCancel(context.Background())
	cancelled()
	// Verify context is cancelled by now.
	<-ctxCancelled.Done()

	fa.accept = func() { time.Sleep(1 * time.Second) }
	err = arl.Accept(ctxCancelled, nil)
	if err != ctxCancelled.Err() {
		t.Errorf("AcceptRateLimiter.Accept() = %v, want %v", err, ctxCancelled.Err())
	}
}

func TestAcceptRateLimiterUsesWait(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("rate: Wait(n=1) would exceed context deadline")
	tests := []struct {
		name    string
		wait    func(ctx context.Context) error
		wantErr error
	}{
		{
			name:    "succeeds via Wait",
			wait:    func(context.Context) error { return nil },
			wantErr: nil,
		},
		{
			name:    "propagates Wait error",
			wait:    func(context.Context) error { return wantErr },
			wantErr: wantErr,
		},
		{
			name:    "propagates context deadline exceeded",
			wait:    func(context.Context) error { return context.DeadlineExceeded },
			wantErr: context.DeadlineExceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fw := &fakeWaiterAcceptor{wait: tc.wait}
			arl := &AcceptRateLimiter{Acceptor: fw}

			err := arl.Accept(context.Background(), nil)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("AcceptRateLimiter.Accept() = %v, want %v", err, tc.wantErr)
			}
			if !fw.waitCalled {
				t.Error("Wait() was not called")
			}
			if fw.acceptCalled {
				t.Error("Accept() was called, want Wait() only")
			}
		})
	}
}

func TestAcceptRateLimiterWaitErrorWithDeadline(t *testing.T) {
	t.Parallel()

	// rate.Limiter.Wait returns this as a plain error when the call cannot be
	// admitted before the context deadline.
	rejectErr := errors.New("rate: Wait(n=1) would exceed context deadline")
	// rate.Limiter.Wait returns this for a limiter with burst 0. It is not
	// caused by the context deadline.
	burstErr := errors.New("rate: Wait(n=1) exceeds limiter's burst 0")
	tests := []struct {
		name        string
		waitErr     error
		hasDeadline bool
		wantIs      []error
		wantNotIs   []error
	}{
		{
			name:        "rejection before deadline wraps DeadlineExceeded",
			waitErr:     rejectErr,
			hasDeadline: true,
			wantIs:      []error{context.DeadlineExceeded, rejectErr},
		},
		{
			name:        "rejection without deadline is returned unchanged",
			waitErr:     rejectErr,
			hasDeadline: false,
			wantIs:      []error{rejectErr},
			wantNotIs:   []error{context.DeadlineExceeded},
		},
		{
			name:        "other Wait error with deadline is returned unchanged",
			waitErr:     burstErr,
			hasDeadline: true,
			wantIs:      []error{burstErr},
			wantNotIs:   []error{context.DeadlineExceeded},
		},
		{
			name:        "DeadlineExceeded is returned unchanged",
			waitErr:     context.DeadlineExceeded,
			hasDeadline: true,
			wantIs:      []error{context.DeadlineExceeded},
		},
		{
			name:        "Canceled is not turned into DeadlineExceeded",
			waitErr:     context.Canceled,
			hasDeadline: true,
			wantIs:      []error{context.Canceled},
			wantNotIs:   []error{context.DeadlineExceeded},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			if tc.hasDeadline {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Hour)
				defer cancel()
			}
			arl := &AcceptRateLimiter{Acceptor: &fakeWaiterAcceptor{
				wait: func(context.Context) error { return tc.waitErr },
			}}

			err := arl.Accept(ctx, nil)
			for _, want := range tc.wantIs {
				if !errors.Is(err, want) {
					t.Errorf("AcceptRateLimiter.Accept() = %v, want errors.Is(err, %v)", err, want)
				}
			}
			for _, notWant := range tc.wantNotIs {
				if errors.Is(err, notWant) {
					t.Errorf("AcceptRateLimiter.Accept() = %v, want !errors.Is(err, %v)", err, notWant)
				}
			}
		})
	}
}

func TestAcceptRateLimiterDoneContextSkipsWait(t *testing.T) {
	t.Parallel()

	// Wait returns an error that is not a context error. If Accept consulted
	// Wait on an already done context, it would report this error instead of
	// ctx.Err().
	waitErr := errors.New("rate: Wait(n=1) exceeds limiter's burst 0")
	tests := []struct {
		name    string
		newCtx  func() (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "canceled context with a deadline",
			newCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
				cancel()
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
		{
			name: "expired deadline",
			newCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Minute))
			},
			wantErr: context.DeadlineExceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := tc.newCtx()
			defer cancel()
			fw := &fakeWaiterAcceptor{wait: func(context.Context) error { return waitErr }}
			arl := &AcceptRateLimiter{Acceptor: fw}

			err := arl.Accept(ctx, nil)
			if err != tc.wantErr {
				t.Errorf("AcceptRateLimiter.Accept() = %v, want %v", err, tc.wantErr)
			}
			if fw.waitCalled {
				t.Error("Wait() was called on an already done context")
			}
			if fw.acceptCalled {
				t.Error("Accept() was called on an already done context")
			}
		})
	}
}

func TestMinimumRateLimiter(t *testing.T) {
	t.Parallel()

	fa := &FakeAcceptor{accept: func() {}}
	arl := &AcceptRateLimiter{fa}
	var called bool
	fa.accept = func() { called = true }
	m := &MinimumRateLimiter{RateLimiter: arl, Minimum: 10 * time.Millisecond}

	err := m.Accept(context.Background(), nil)
	if err != nil {
		t.Errorf("MinimumRateLimiter.Accept = %v, want nil", err)
	}
	if !called {
		t.Errorf("`called` = false, want true")
	}

	// Use context that has been cancelled and expect a context error returned.
	ctxCancelled, cancelled := context.WithCancel(context.Background())
	cancelled()
	// Verify context is cancelled by now.
	<-ctxCancelled.Done()
	called = false
	err = m.Accept(ctxCancelled, nil)
	if err != ctxCancelled.Err() {
		t.Errorf("AcceptRateLimiter.Accept() = %v, want %v", err, ctxCancelled.Err())
	}
	if called {
		t.Errorf("`called` = true, want false")
	}
}

func TestTickerRateLimiter_Tick(t *testing.T) {
	t.Parallel()

	trl := NewTickerRateLimiter(100, time.Second)
	err := trl.Accept(context.Background(), nil)
	if err != nil {
		t.Errorf("TickerRateLimiter.Accept = %v, want nil", err)
	}
}

func TestTickerRateLimiter_Cancel(t *testing.T) {
	t.Parallel()

	trl := NewTickerRateLimiter(1, time.Hour)
	// Use context that has been cancelled and expect a context error returned.
	ctxCancelled, cancelled := context.WithCancel(context.Background())
	cancelled()
	// Verify context is cancelled by now.
	<-ctxCancelled.Done()
	err := trl.Accept(ctxCancelled, nil)
	if err != ctxCancelled.Err() {
		t.Errorf("TickerRateLimiter.Accept() = %v, want %v", err, ctxCancelled.Err())
	}
}

func TestCompositeRateLimiter(t *testing.T) {
	t.Parallel()

	var calledA bool
	fa := &FakeAcceptor{accept: func() { calledA = true }}
	arl := &AcceptRateLimiter{fa}
	rl := NewCompositeRateLimiter(arl)

	// Call default.
	err := rl.Accept(context.Background(), nil)
	if err != nil {
		t.Errorf("CompositeRateLimiter.Accept = %v, want nil", err)
	}
	if !calledA {
		t.Errorf("`calledA` = false, want true")
	}

	calledA = false
	calledB := false
	fb := &FakeAcceptor{accept: func() { calledB = true }}
	brl := &AcceptRateLimiter{fb}
	rl.Register("Meshes", "", brl)

	// Call registered rate limiter.
	err = rl.Accept(context.Background(), &CallContextKey{Service: "Meshes"})
	if err != nil {
		t.Errorf("CompositeRateLimiter.Accept = %v, want nil", err)
	}
	if !calledB {
		t.Errorf("`calledB` = false, want true")
	}
	if calledA {
		t.Errorf("`calledA` = true, want false")
	}

	calledB = false
	// Call default rate limiter when registered is not found
	err = rl.Accept(context.Background(), &CallContextKey{Service: "service-does-not-exist"})
	if err != nil {
		t.Errorf("CompositeRateLimiter.Accept = %v, want nil", err)
	}
	if !calledA {
		t.Errorf("`calledA` = false, want true")
	}
	if calledB {
		t.Errorf("`calledB` = true, want false")
	}

	calledA = false
	calledC := false
	fc := &FakeAcceptor{accept: func() { calledC = true }}
	crl := &AcceptRateLimiter{fc}
	rl.Register("", "Get", crl)

	// Call rate limiter for network service when no project was specified
	err = rl.Accept(context.Background(), &CallContextKey{ProjectID: "project-does-not-exist", Service: "Networks", Operation: "Get"})
	if err != nil {
		t.Errorf("CompositeRateLimiter.Accept = %v, want nil", err)
	}
	if !calledC {
		t.Errorf("`calledC` = false, want true")
	}
	if calledA {
		t.Errorf("`calledA` = true, want false")
	}
	if calledB {
		t.Errorf("`calledB` = true, want false")
	}
}

type CountingRateLimiter int

func (crl *CountingRateLimiter) Accept(_ context.Context, key *CallContextKey) error {
	*crl++
	return nil
}

func (*CountingRateLimiter) Observe(context.Context, error, *RateLimitKey) {}

func TestCompositeRateLimiter_Table(t *testing.T) {
	t.Parallel()

	def := new(CountingRateLimiter)
	rl := NewCompositeRateLimiter(def)
	defNetRL := new(CountingRateLimiter)
	rl.Register("networks", "", defNetRL)
	getNetRL := new(CountingRateLimiter)
	rl.Register("networks", "get", getNetRL)

	for _, project := range []string{"", "projectB", "project-does-not-exist"} {
		for _, service := range []string{"", "networks", "service-does-not-exist"} {
			for _, operation := range []string{"", "get", "operation-does-not-exist"} {
				key := &CallContextKey{
					ProjectID: project,
					Service:   service,
					Operation: operation,
				}
				err := rl.Accept(context.Background(), key)
				if err != nil {
					t.Errorf("CompositeRateLimiter.Accept = %v, want nil", err)
				}
			}
		}
	}

	if *def != 18 {
		t.Errorf("def served %d calls, want = 18", *def)
	}
	if *defNetRL != 6 {
		t.Errorf("defNetRL served %d calls, want = 6", *defNetRL)
	}
	if *getNetRL != 3 {
		t.Errorf("getNetRL served %d calls, want = 3", *getNetRL)
	}
}
