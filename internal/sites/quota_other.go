//go:build !linux

package sites

import (
	"errors"
	"os"
)

func configureDiskQuota(string) (quotaBackend, int64, error) {
	if os.Getenv("AERIS_XFS_QUOTAS") != "" && os.Getenv("AERIS_XFS_QUOTAS") != "false" {
		return nil, 0, errors.New("XFS project quotas require Linux")
	}
	return nil, 0, nil
}
