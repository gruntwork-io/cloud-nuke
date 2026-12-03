package clouddriver

import (
	"testing"

	"github.com/gruntwork-io/cloud-nuke/util"
	"github.com/stretchr/testify/require"
)

func TestADriverErrorReadsAsTheAWSErrorCloudNukesChecksKnow(t *testing.T) {
	require.True(t, util.IsWarningError(&Error{Kind: "dependencyViolation", Message: "the group is in use"}))
	require.True(t, util.IsThrottlingError(&Error{Kind: "throttled", Message: "rate exceeded"}))
	// A service control policy's deny warns only under the code cloud-nuke's own code warns for, as a
	// config recorder's delete does there and an RDS group's does not.
	scp := "with an explicit deny in a service control policy"
	require.True(t, util.IsWarningError(&Error{Kind: "accessDenied", CloudCode: "AccessDeniedException", Message: scp}))
	require.False(t, util.IsWarningError(&Error{Kind: "accessDenied", CloudCode: "AccessDenied", Message: scp}))
	require.Equal(t, "ResourceConflict", (&Error{Kind: "conflict", CloudCode: "ResourceConflict"}).ErrorCode(), "the cloud's own code where the kind has none")
	require.False(t, util.IsWarningError(&Error{Kind: "conflict", CloudCode: "ResourceConflict"}))
	require.False(t, util.IsWarningError(&Error{Kind: "notDeletable", Message: "its termination protection is on"}))
	require.False(t, util.IsWarningError(&Error{Kind: "accessDenied", Message: "not authorized"}))
}

// A scope status the client does not know is read as unknown, so a list never looks complete because
// of a status added later.
func TestAnUnknownScopeStatusIsUnread(t *testing.T) {
	require.True(t, unreadStatus("someday"))
	require.True(t, unreadStatus("unknown"))
	require.False(t, unreadStatus("ok"))
	require.False(t, unreadStatus("disabled"))
}
