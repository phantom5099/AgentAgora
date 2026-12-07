// Command agora is the single-binary entrypoint and sole composition root for AgentAgora.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/edge/cli"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
	"github.com/phantom5099/AgentAgora/app/edge/mcp"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
	"github.com/phantom5099/AgentAgora/web"
)

func main() {
	hooks := cli.Hooks{
		RunServe: runServe,
		RunMCP:   runMCP,
		Ensure: func(ctx context.Context, dataDir, explicitURL string, port int) (cli.Daemon, error) {
			c, err := httpapi.EnsureDaemon(ctx, dataDir, explicitURL, port)
			if err != nil {
				return nil, err
			}
			return &daemonAdapter{Client: c}, nil
		},
		Discover: func(ctx context.Context, dataDir, explicitURL string) (cli.Daemon, error) {
			c, err := httpapi.DiscoverClient(ctx, dataDir, explicitURL)
			if err != nil {
				return nil, err
			}
			return &daemonAdapter{Client: c}, nil
		},
	}

	if err := cli.Run(os.Args[1:], hooks); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

type daemonAdapter struct {
	*httpapi.Client
}

func (a *daemonAdapter) Status(ctx context.Context) (cli.DaemonStatus, error) {
	st, err := a.Client.Status(ctx)
	if err != nil {
		return cli.DaemonStatus{}, err
	}
	return cli.DaemonStatus{
		Version:     st.Version,
		PID:         st.PID,
		StartedAt:   st.StartedAt,
		DataDir:     st.DataDir,
		RoomCount:   st.RoomCount,
		OnlineCount: st.OnlineCount,
		Rooms:       st.Rooms,
	}, nil
}

// roomHarnessBridge connects room.Service and harness.Service at the composition root without cross-domain imports.
type roomHarnessBridge struct {
	rooms     *room.Service
	harnesses *harness.Service
}

func (b *roomHarnessBridge) CheckSummonTarget(ctx context.Context, roomName, handle string) (string, string, error) {
	return b.rooms.CheckSummonTarget(ctx, roomName, handle)
}

func (b *roomHarnessBridge) StageSummon(ctx context.Context, in harness.StageInput) (harness.StageToken, int64, error) {
	st, msg, err := b.rooms.StageSummon(ctx, room.StageSummonParams{
		Room:              in.Room,
		Handle:            in.Handle,
		CallerHandle:      in.CallerHandle,
		Driver:            in.Driver,
		ExternalSessionID: in.ExternalSessionID,
		WakePolicy:        in.WakePolicy,
		DriverMeta:        in.DriverMeta,
		CWD:               in.CWD,
		HandoffBody:       in.HandoffBody,
		ReceiptStatus:     in.ReceiptStatus,
	})
	return st, msg.Seq, err
}

func (b *roomHarnessBridge) RollbackSummon(ctx context.Context, token harness.StageToken) error {
	st, ok := token.(room.SummonStaging)
	if !ok {
		return nil
	}
	return b.rooms.RollbackSummon(ctx, st)
}

func (b *roomHarnessBridge) BindMemberDriver(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error {
	return b.rooms.BindMemberDriver(ctx, roomName, handle, drv, extSessionID, wakePolicy, meta)
}

func (b *roomHarnessBridge) InspectWakeTarget(ctx context.Context, roomName, handle string) (harness.TargetCheckSnapshot, error) {
	rm, mem, err := b.rooms.GetRoomAndMember(ctx, roomName, handle)
	if err != nil {
		return harness.TargetCheckSnapshot{}, err
	}
	return harness.TargetCheckSnapshot{
		Waiting:           b.rooms.IsWaiting(roomName, handle),
		LoopGuardPaused:   rm.IsLoopGuardPaused(),
		Closed:            rm.Closed,
		Driver:            mem.Driver,
		ExternalSessionID: mem.ExternalSessionID,
		WakePolicy:        mem.WakePolicy,
		CWD:               mem.CWD,
		DriverMeta:        mem.DriverMeta,
		ReadSeq:           mem.ReadSeq,
	}, nil
}

func (b *roomHarnessBridge) DispatchWake(req room.WakeDispatchRequest) (room.DeliveryReceipt, bool) {
	out, handled := b.harnesses.EvaluateWake(harness.WakeEvalInput{
		Room:              req.Room,
		Handle:            req.Member.Handle,
		Driver:            req.Member.Driver,
		ExternalSessionID: req.Member.ExternalSessionID,
		WakePolicy:        req.Member.WakePolicy,
		HasLiveSession:    req.HasLiveSession,
		Sender:            req.Sender,
		Seq:               req.Seq,
	})
	if !handled {
		return room.DeliveryReceipt{}, false
	}
	return room.DeliveryReceipt{
		Handle: req.Member.Handle,
		Status: out.Status,
		Note:   out.Note,
	}, true
}

func resolveDir(flagVal string) (string, error) {
	if strings.TrimSpace(flagVal) != "" {
		return flagVal, nil
	}
	return paths.DataDir()
}

func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	hostFlag := fs.String("host", paths.DefaultHost, "Bind address (loopback recommended)")
	portFlag := fs.Int("port", paths.DefaultPort, "Port to listen on")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dataDir, err := resolveDir(*dataDirFlag)
	if err != nil {
		return err
	}
	if err := paths.EnsureDir(dataDir); err != nil {
		return err
	}

	st, err := sqlite.Open(paths.DBFile(dataDir))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	roomSvc := room.NewService(st)
	bridge := &roomHarnessBridge{rooms: roomSvc}
	harnessSvc := harness.NewService(ctx, harness.NewRegistry(dataDir), bridge)
	defer harnessSvc.Close()
	harnessSvc.SetOnWakeChange(func(rn string) {
		roomSvc.NotifySync(rn, "waker")
	})
	bridge.harnesses = harnessSvc
	roomSvc.SetWakeDispatcher(bridge)

	mcpInst := mcp.New(roomSvc, harnessSvc)
	srv := httpapi.NewServer(roomSvc, harnessSvc, httpapi.Options{
		DataDir:    dataDir,
		Host:       *hostFlag,
		Port:       *portFlag,
		MCPHandler: mcpInst.HTTPHandler(),
		UIFS:       web.DistFS(),
	})
	return srv.ListenAndServe(ctx)
}

func runMCP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	portFlag := fs.Int("port", paths.DefaultPort, "Default daemon port if auto-starting")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// Stdio JSON-RPC framing requires zero stray output on stdout.
	log.SetOutput(os.Stderr)

	dataDir, err := resolveDir(*dataDirFlag)
	if err != nil {
		return err
	}
	client, err := httpapi.EnsureDaemon(ctx, dataDir, *urlFlag, *portFlag)
	if err != nil {
		return err
	}
	_ = client.SyncEnv(ctx, harness.CollectAmbientEnv())

	inst := mcp.New(client, client)
	cleanCtx := context.WithoutCancel(ctx)
	defer func() {
		dctx, cancel := context.WithTimeout(cleanCtx, 2*time.Second)
		defer cancel()
		_ = inst.Close(dctx)
	}()
	return inst.RunStdio(ctx)
}
