package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRootRegistersStatusCommand(t *testing.T) {
	root := newRootCmd("test")
	cmd, _, err := root.Find([]string{"status"})
	require.NoError(t, err)
	require.Equal(t, "status", cmd.Name())
}
