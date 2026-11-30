package clouddriver

import (
	"testing"

	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/stretchr/testify/require"
)

func TestADriverErrorReadsAsTheAWSErrorCloudNukesChecksKnow(t *testing.T) {
	require.True(t, util.IsWarningError(&Error{Kind: "dependencyViolation", Message: "the group is in use"}))
	require.True(t, util.IsThrottlingError(&Error{Kind: "throttled", Message: "rate exceeded"}))
	require.True(t, util.IsWarningError(&Error{Kind: "accessDenied", Message: "with an explicit deny in a service control policy"}))
	require.Equal(t, "ResourceConflict", (&Error{Kind: "conflict", CloudCode: "ResourceConflict"}).ErrorCode(), "the cloud's own code where the kind has none")
	require.False(t, util.IsWarningError(&Error{Kind: "conflict", CloudCode: "ResourceConflict"}))
	require.False(t, util.IsWarningError(&Error{Kind: "notDeletable", Message: "its termination protection is on"}))
	require.False(t, util.IsWarningError(&Error{Kind: "accessDenied", Message: "not authorized"}))
}
