//go:build !goolm

package matrix

import (
	"context"

	"github.com/42wim/matterircd/bridge"
	"github.com/matterbridge/matrixclient"
)

func (m *Matrix) encryptionOptions(context.Context, bridge.Credentials) ([]matrixclient.Option, error) {
	if m.cfg.Matrix().EncryptionDir != "" {
		logger.Warn("matrix: EncryptionDir is set but end-to-end encryption NOT ENABLED - make sure built with `CGO_ENABLED=1` and `-tags=goolm`")

		return nil, nil
	}

	logger.Info("matrix: end-to-end encryption NOT ENABLED - make sure built with `CGO_ENABLED=1` and `-tags=goolm`")

	return nil, nil
}
