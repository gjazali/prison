package isolator

import (
	"context"
	"errors"
	"testing"
)

type basicBuilder struct{}

func (basicBuilder) Build(context.Context, BuildSpec) error { return nil }
func (basicBuilder) ComposeImage(context.Context, string, string, []string) error {
	return nil
}

type managedBuilder struct {
	basicBuilder
	released   int
	deleted    int
	deleteResp bool
	releaseErr error
	deleteErr  error
}

func (b *managedBuilder) ReleaseBuilder(context.Context) error {
	b.released++
	return b.releaseErr
}

func (b *managedBuilder) DeleteBuilder(context.Context) (bool, error) {
	b.deleted++
	return b.deleteResp, b.deleteErr
}

func TestBoxTransportReady(t *testing.T) {
	cases := []struct {
		transport BoxTransport
		want      bool
	}{
		{BoxTransport{}, false},
		{BoxTransport{Kind: TransportTCP}, false},
		{BoxTransport{Address: "192.168.100.10"}, false},
		{BoxTransport{Kind: TransportTCP, Address: "192.168.100.10"}, true},
		{BoxTransport{Kind: TransportVsock, Address: "/tmp/box.sock"}, true},
	}
	for _, tc := range cases {
		if got := tc.transport.Ready(); got != tc.want {
			t.Errorf("%+v.Ready() = %v, want %v", tc.transport, got, tc.want)
		}
	}
}

func TestOptionalBuilderLifecycleHelpers(t *testing.T) {
	ctx := context.Background()
	if err := ReleaseBuilder(ctx, basicBuilder{}); err != nil {
		t.Fatalf("ReleaseBuilder(basic) = %v, want nil", err)
	}
	if deleted, err := DeleteBuilder(ctx, basicBuilder{}); err != nil || deleted {
		t.Fatalf("DeleteBuilder(basic) = %v, %v, want false, nil", deleted, err)
	}

	managed := &managedBuilder{deleteResp: true}
	if err := ReleaseBuilder(ctx, managed); err != nil || managed.released != 1 {
		t.Fatalf("ReleaseBuilder(managed) = %v, count=%d", err, managed.released)
	}
	if deleted, err := DeleteBuilder(ctx, managed); err != nil || !deleted || managed.deleted != 1 {
		t.Fatalf("DeleteBuilder(managed) = %v, %v, count=%d", deleted, err, managed.deleted)
	}

	wantErr := errors.New("busy")
	managed.releaseErr = wantErr
	managed.deleteErr = wantErr
	if err := ReleaseBuilder(ctx, managed); !errors.Is(err, wantErr) {
		t.Fatalf("ReleaseBuilder(err) = %v, want %v", err, wantErr)
	}
	if _, err := DeleteBuilder(ctx, managed); !errors.Is(err, wantErr) {
		t.Fatalf("DeleteBuilder(err) = %v, want %v", err, wantErr)
	}
}
