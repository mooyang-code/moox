package spacecontext

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/codec"
)

func TestWithSpaceID(t *testing.T) {
	got, ok := FromContext(WithSpaceID(context.Background(), "crypto"))
	require.True(t, ok)
	require.Equal(t, "crypto", got)

	got, ok = FromContext(WithSpaceID(context.Background(), ""))
	require.False(t, ok)
	require.Empty(t, got)

	got, ok = FromContext(context.Background())
	require.False(t, ok)
	require.Empty(t, got)
}

func TestFromContextReadsNativeMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata codec.MetaData
		want     string
		ok       bool
	}{
		{name: "canonical", metadata: codec.MetaData{SpaceIDHeader: []byte("crypto")}, want: "crypto", ok: true},
		{name: "lowercase and whitespace", metadata: codec.MetaData{"x-space-id": []byte(" crypto ")}, want: "crypto", ok: true},
		{name: "identical aliases", metadata: codec.MetaData{SpaceIDHeader: []byte("crypto"), "x-space-id": []byte("crypto")}, want: "crypto", ok: true},
		{name: "conflicting aliases", metadata: codec.MetaData{SpaceIDHeader: []byte("crypto"), "x-space-id": []byte("stock")}, want: "", ok: false},
		{name: "blank", metadata: codec.MetaData{SpaceIDHeader: []byte("   ")}, want: "", ok: false},
		{name: "missing", metadata: nil, want: "", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, message := codec.WithNewMessage(context.Background())
			defer codec.PutBackMessage(message)
			message.WithServerMetaData(tc.metadata)
			got, ok := FromContext(ctx)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.ok, ok)

			_, err := spaceServerFilter(ctx, nil, func(ctx context.Context, _ interface{}) (interface{}, error) {
				filtered, filteredOK := FromContext(ctx)
				require.Equal(t, tc.want, filtered)
				require.Equal(t, tc.ok, filteredOK)
				return nil, nil
			})
			require.NoError(t, err)
		})
	}
}

func TestFromContextPrefersExplicitSpaceID(t *testing.T) {
	ctx, message := codec.WithNewMessage(context.Background())
	defer codec.PutBackMessage(message)
	message.WithServerMetaData(map[string][]byte{SpaceIDHeader: []byte("wrong")})
	got, ok := FromContext(WithSpaceID(ctx, " crypto "))
	require.True(t, ok)
	require.Equal(t, "crypto", got)
}

func TestCallerSpace(t *testing.T) {
	t.Run("missing without trpc message", func(t *testing.T) {
		space, scoped, err := CallerSpace(context.Background())
		require.NoError(t, err)
		require.False(t, scoped)
		require.Empty(t, space)
	})

	t.Run("ignores WithSpaceID and reads ServerMetaData directly", func(t *testing.T) {
		space, scoped, err := CallerSpace(WithSpaceID(context.Background(), "crypto"))
		require.NoError(t, err)
		require.False(t, scoped)
		require.Empty(t, space)
	})

	for _, tc := range []struct {
		name      string
		metadata  codec.MetaData
		wantSpace string
		wantScope bool
		wantErr   error
	}{
		{name: "missing header", metadata: codec.MetaData{"X-Other": []byte("v")}, wantSpace: "", wantScope: false, wantErr: nil},
		{name: "nil metadata", metadata: nil, wantSpace: "", wantScope: false, wantErr: nil},
		{name: "canonical single value", metadata: codec.MetaData{SpaceIDHeader: []byte("crypto")}, wantSpace: "crypto", wantScope: true, wantErr: nil},
		{name: "lowercase trimmed value", metadata: codec.MetaData{"x-space-id": []byte(" stockcn ")}, wantSpace: "stockcn", wantScope: true, wantErr: nil},
		{name: "identical case-insensitive aliases", metadata: codec.MetaData{SpaceIDHeader: []byte("crypto"), "x-space-id": []byte(" crypto ")}, wantSpace: "crypto", wantScope: true, wantErr: nil},
		{name: "empty header", metadata: codec.MetaData{SpaceIDHeader: []byte("")}, wantSpace: "", wantScope: true, wantErr: ErrEmptySpace},
		{name: "whitespace header", metadata: codec.MetaData{"x-space-id": []byte("   \t ")}, wantSpace: "", wantScope: true, wantErr: ErrEmptySpace},
		{name: "conflicting headers", metadata: codec.MetaData{SpaceIDHeader: []byte("crypto"), "x-space-id": []byte("stockcn")}, wantSpace: "", wantScope: true, wantErr: ErrConflictingSpace},
		{name: "conflicting empty and non-empty headers", metadata: codec.MetaData{SpaceIDHeader: []byte("crypto"), "x-space-id": []byte("   ")}, wantSpace: "", wantScope: true, wantErr: ErrConflictingSpace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, message := codec.WithNewMessage(context.Background())
			defer codec.PutBackMessage(message)
			message.WithServerMetaData(tc.metadata)

			space, scoped, err := CallerSpace(ctx)
			require.Equal(t, tc.wantSpace, space)
			require.Equal(t, tc.wantScope, scoped)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
