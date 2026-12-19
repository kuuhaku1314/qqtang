package probe

import (
	"fmt"

	"qqtang/internal/server/application"
)

// New initializes both services eagerly. Guard lazy initialization for partial servers.
func (server *Server) players() (*application.PlayerService, error) {
	if server == nil || server.playerStore == nil {
		return nil, fmt.Errorf("player store is unavailable")
	}
	server.applicationMu.Lock()
	defer server.applicationMu.Unlock()
	if server.playerService != nil {
		return server.playerService, nil
	}
	service, err := application.NewPlayerService(server.playerStore, server.equipmentCatalog)
	if err != nil {
		return nil, err
	}
	server.playerService = service
	return service, nil
}

func (server *Server) worldState() *application.World {
	if server == nil {
		return nil
	}
	server.applicationMu.Lock()
	defer server.applicationMu.Unlock()
	if server.world == nil {
		server.world = application.NewWorld()
	}
	return server.world
}
