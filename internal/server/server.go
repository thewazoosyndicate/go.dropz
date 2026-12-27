package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/dropz/dropz/internal/model"
	"github.com/dropz/dropz/internal/protocol"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Manager defines the operations the server needs from the business layer
type Manager interface {
	// Reads
	GetDiscoveredCameras() []*model.DiscoveredCamera
	GetManagedCameras() []*model.ManagedCamera
	GetSyncQueue() []*model.SyncQueueEntry
	GetGroups() []*model.Group
	// Camera
	ManageCamera(cameraID string) (*model.ManagedCamera, error)
	UnmanageCamera(cameraID string) error
	PairCamera(cameraID string) (*model.ManagedCamera, error)
	ForgetCamera(cameraID string) error
	// Sync
	ForceSync(cameraID string) (*model.SyncQueueEntry, error)
	CancelSync(cameraID string) error
	GetSyncHistory(limit int, cameraID string) []*model.SyncSession
	SetCameraAlias(cameraID, alias string) (*model.CameraWithState, error)
	GetVideosByCamera(cameraID string, startDate, endDate time.Time, limit, offset int) ([]*model.VideoFile, int, error)
	// Groups
	CreateGroup(name string, cameraIDs []string) (*model.Group, error)
	UpdateGroup(groupID, name string, cameraIDs []string) (*model.Group, error)
	DeleteGroup(groupID string) error
	MoveCamerasToGroup(cameraIDs []string, groupID string) ([]*model.Group, error)
	SetGroupSync(groupID string, paused, exclusive bool) ([]*model.Group, error)
	// Media browser
	GetCameraMedia(cameraID string) ([]model.CameraMediaItem, time.Time, error)
	RequestMediaDownload(cameraID string, fileNames []string) (*model.SyncQueueEntry, error)
	PreviewMedia(cameraID, cameraPath string) error
	PreviewVideo(videoPath string) (string, error)
	SetPreviewSession(cameraID string, enabled bool) error
	DisarmPreviews()
	// Trim
	VideoKeyframes(videoPath string) ([]int64, int64, error)
	TrimVideo(videoPath string, startMs, endMs int64) (*model.TrimResult, error)
	// Camera settings (BLE)
	GetCameraSettings(cameraID string) ([]model.CameraSetting, time.Time, error)
	RefreshCameraSettings(cameraID string) ([]model.CameraSetting, time.Time, error)
	ApplyCameraSettings(cameraID string, changes map[int32]int64) ([]model.SettingApplyResult, error)
	ApplyGroupSettings(groupID string, changes map[int32]int64) ([]model.GroupSettingsResult, error)
	// Config
	GetConfig() model.Config
	UpdateSetting(settingName string, value interface{}) (model.Config, error)
	ResetSetting(settingName string) (model.Config, error)
	BluetoothProblem() string
	// Notifications
	SetNotifier(notifier func())
}

const (
	drainTimeout   = 5 * time.Second
	updateCoalesce = 250 * time.Millisecond
	// Longer than a client takes to reconnect its streams
	uiGoneAfter = 15 * time.Second
)

// rpcError maps domain errors to gRPC status codes.
func rpcError(err error) error {
	switch {
	case errors.Is(err, model.ErrCameraNotFound), errors.Is(err, model.ErrGroupNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, model.ErrNotManagedPaired), errors.Is(err, model.ErrBluetoothUnavailable):
		return status.Error(codes.FailedPrecondition, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

// DropzServer implements the DropzService gRPC service
type DropzServer struct {
	protocol.UnimplementedDropzServiceServer
	manager Manager
	log     *slog.Logger
	server  *grpc.Server

	// One wake-up channel per open Watch stream
	watchers   map[chan struct{}]struct{}
	watchersMu sync.Mutex

	heartbeatInterval time.Duration
	updates           chan struct{}
	ctx               context.Context
	cancel            context.CancelFunc
	wg                sync.WaitGroup
}

// NewDropzServer creates a new DropzServer
func NewDropzServer(manager Manager, log *slog.Logger) *DropzServer {
	ctx, cancel := context.WithCancel(context.Background())
	return &DropzServer{
		manager:           manager,
		log:               log.With("component", "server"),
		watchers:          make(map[chan struct{}]struct{}),
		heartbeatInterval: 10 * time.Second,
		updates:           make(chan struct{}, 1),
		ctx:               ctx,
		cancel:            cancel,
	}
}

// unaryShutdownInterceptor rejects unary RPCs once shutdown has started.
func (s *DropzServer) unaryShutdownInterceptor(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	if s.ctx.Err() != nil {
		return nil, status.Error(codes.Unavailable, "server is shutting down")
	}
	return handler(ctx, req)
}

// streamShutdownInterceptor rejects new streams once shutdown has started.
func (s *DropzServer) streamShutdownInterceptor(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if s.ctx.Err() != nil {
		return status.Error(codes.Unavailable, "server is shutting down")
	}
	return handler(srv, ss)
}

// unaryLogInterceptor records every RPC outcome so handlers stay log-free.
func (s *DropzServer) unaryLogInterceptor(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	s.logRPC(info.FullMethod, start, err)
	return resp, err
}

// streamLogInterceptor records stream RPC outcomes; a nil return is the
// normal client disconnect.
func (s *DropzServer) streamLogInterceptor(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	start := time.Now()
	err := handler(srv, ss)
	s.logRPC(info.FullMethod, start, err)
	return err
}

// logRPC levels by outcome: client-side codes Warn, server faults Error.
func (s *DropzServer) logRPC(method string, start time.Time, err error) {
	if err == nil {
		s.log.Debug("RPC completed", "method", method, "elapsed", time.Since(start))
		return
	}
	st, _ := status.FromError(err)
	attrs := []any{"method", method, "code", st.Code().String(), "elapsed", time.Since(start), "err", err}
	switch st.Code() {
	case codes.NotFound, codes.InvalidArgument, codes.FailedPrecondition,
		codes.Unavailable, codes.Canceled, codes.DeadlineExceeded:
		s.log.Warn("RPC failed", attrs...)
	default:
		s.log.Error("RPC failed", attrs...)
	}
}

// Listen binds the gRPC address without serving anything yet.
// A package-level func with no DropzServer so main can claim the port before
// constructing anything that touches the Bluetooth adapter: a second instance
// must fail and exit without having created (and abandoned) a CoreBluetooth
// central manager.
func Listen(address string) (net.Listener, error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s: %w", address, err)
	}
	return listener, nil
}

// Start binds and serves in one call.
func (s *DropzServer) Start(address string) error {
	listener, err := Listen(address)
	if err != nil {
		return err
	}
	s.Serve(listener)
	return nil
}

// Serve starts handling RPCs on a listener from Listen.
func (s *DropzServer) Serve(listener net.Listener) {
	address := listener.Addr().String()
	s.manager.SetNotifier(s.NotifyUpdate)

	// Log interceptors first so shutdown-refused RPCs are recorded too
	s.server = grpc.NewServer(
		grpc.ChainUnaryInterceptor(s.unaryLogInterceptor, s.unaryShutdownInterceptor),
		grpc.ChainStreamInterceptor(s.streamLogInterceptor, s.streamShutdownInterceptor),
	)
	protocol.RegisterDropzServiceServer(s.server, s)

	s.log.Info("gRPC server started", "address", address)

	// Tracked in wg so a Serve error cannot log after the shutdown line
	s.wg.Add(2)
	go s.broadcastUpdates()
	go func() {
		defer s.wg.Done()
		if err := s.server.Serve(listener); err != nil {
			s.log.Error("gRPC server error", "err", err)
		}
	}()
}

// Stop drains running RPCs, then drops whatever does not drain: a client that
// stopped reading must not hold up the camera teardown that follows.
func (s *DropzServer) Stop() {
	s.cancel()
	if s.server != nil {
		force := time.AfterFunc(drainTimeout, s.server.Stop)
		s.server.GracefulStop()
		force.Stop()
	}
	s.wg.Wait()
	s.log.Info("gRPC server stopped")
}

// NotifyUpdate tells every Watch stream that state changed.
func (s *DropzServer) NotifyUpdate() {
	signal(s.updates)
}

// signal wakes a receiver without waiting; one pending wake-up is enough,
// since the receiver reads fresh state.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// broadcastUpdates coalesces bursts: BLE advertisements can notify several
// times per second and each update is a full snapshot per stream.
func (s *DropzServer) broadcastUpdates() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.updates:
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(updateCoalesce):
		}
		s.watchersMu.Lock()
		for ch := range s.watchers {
			signal(ch)
		}
		s.watchersMu.Unlock()
	}
}

// watchStream serves one Watch stream until the client leaves. Each stream
// sends from its own goroutine, so a slow client delays nobody else.
func (s *DropzServer) watchStream(stream grpc.ServerStream, kind string, send func(heartbeat bool) error) error {
	// Registered before the first snapshot, or a change in between is lost
	updates := make(chan struct{}, 1)
	s.watchersMu.Lock()
	s.watchers[updates] = struct{}{}
	s.watchersMu.Unlock()
	defer func() {
		s.watchersMu.Lock()
		delete(s.watchers, updates)
		last := len(s.watchers) == 0
		s.watchersMu.Unlock()
		if last {
			time.AfterFunc(uiGoneAfter, s.releasePreviews)
		}
	}()

	heartbeat := time.NewTicker(s.heartbeatInterval)
	defer heartbeat.Stop()
	err := send(false)
	for err == nil {
		select {
		case <-stream.Context().Done():
			return nil
		case <-s.ctx.Done():
			return nil
		case <-updates:
			err = send(false)
		case <-heartbeat.C:
			err = send(true)
		}
	}
	// The usual way to learn that a client closed its stream
	s.log.Debug("Watch stream ended", "kind", kind, "err", err)
	return nil
}

// releasePreviews closes the camera links nobody looks at any more: on macOS
// the app outlives its window, and the computer would stay on the camera's WiFi.
func (s *DropzServer) releasePreviews() {
	s.watchersMu.Lock()
	gone := len(s.watchers) == 0
	s.watchersMu.Unlock()
	if gone && s.ctx.Err() == nil {
		s.manager.DisarmPreviews()
	}
}

// GetDiscoveredCameras implements the GetDiscoveredCameras RPC method
func (s *DropzServer) GetDiscoveredCameras(ctx context.Context, req *protocol.GetDiscoveredCamerasRequest) (*protocol.GetDiscoveredCamerasResponse, error) {
	cameras := s.manager.GetDiscoveredCameras()
	proto := make([]*protocol.DiscoveredCamera, len(cameras))
	for i, cam := range cameras {
		proto[i] = toProtoDiscoveredCamera(cam)
	}
	return &protocol.GetDiscoveredCamerasResponse{Cameras: proto, BluetoothProblem: s.manager.BluetoothProblem()}, nil
}

// WatchDiscoveredCameras implements the streaming RPC
func (s *DropzServer) WatchDiscoveredCameras(req *protocol.GetDiscoveredCamerasRequest, stream protocol.DropzService_WatchDiscoveredCamerasServer) error {
	return s.watchStream(stream, "discovered", func(heartbeat bool) error {
		if heartbeat {
			return stream.Send(&protocol.GetDiscoveredCamerasResponse{
				Cameras: []*protocol.DiscoveredCamera{}, NoChanges: true, Heartbeat: true,
			})
		}
		resp, err := s.GetDiscoveredCameras(stream.Context(), req)
		if err != nil {
			return err
		}
		return stream.Send(resp)
	})
}

// GetManagedCameras implements the GetManagedCameras RPC method
func (s *DropzServer) GetManagedCameras(ctx context.Context, req *protocol.GetManagedCamerasRequest) (*protocol.GetManagedCamerasResponse, error) {
	cameras := s.manager.GetManagedCameras()
	proto := make([]*protocol.ManagedCamera, len(cameras))
	for i, cam := range cameras {
		proto[i] = toProtoManagedCamera(cam)
	}
	return &protocol.GetManagedCamerasResponse{Cameras: proto}, nil
}

// WatchManagedCameras implements the streaming RPC
func (s *DropzServer) WatchManagedCameras(req *protocol.GetManagedCamerasRequest, stream protocol.DropzService_WatchManagedCamerasServer) error {
	return s.watchStream(stream, "managed", func(heartbeat bool) error {
		if heartbeat {
			return stream.Send(&protocol.GetManagedCamerasResponse{
				Cameras: []*protocol.ManagedCamera{}, NoChanges: true, Heartbeat: true,
			})
		}
		resp, err := s.GetManagedCameras(stream.Context(), req)
		if err != nil {
			return err
		}
		return stream.Send(resp)
	})
}

// GetSyncQueue implements the GetSyncQueue RPC method
func (s *DropzServer) GetSyncQueue(ctx context.Context, req *protocol.GetSyncQueueRequest) (*protocol.GetSyncQueueResponse, error) {
	queue := s.manager.GetSyncQueue()
	proto := make([]*protocol.SyncQueueEntry, len(queue))
	for i, entry := range queue {
		proto[i] = toProtoSyncQueueEntry(entry)
	}
	return &protocol.GetSyncQueueResponse{Queue: proto}, nil
}

// WatchSyncQueue implements the streaming RPC
func (s *DropzServer) WatchSyncQueue(req *protocol.GetSyncQueueRequest, stream protocol.DropzService_WatchSyncQueueServer) error {
	return s.watchStream(stream, "sync_queue", func(heartbeat bool) error {
		if heartbeat {
			return stream.Send(&protocol.GetSyncQueueResponse{
				Queue: []*protocol.SyncQueueEntry{}, NoChanges: true, Heartbeat: true,
			})
		}
		resp, err := s.GetSyncQueue(stream.Context(), req)
		if err != nil {
			return err
		}
		return stream.Send(resp)
	})
}

// ManageCamera implements the ManageCamera RPC method
func (s *DropzServer) ManageCamera(ctx context.Context, req *protocol.ManageCameraRequest) (*protocol.ManageCameraResponse, error) {
	managedCamera, err := s.manager.ManageCamera(req.CameraId)
	if err != nil {
		return nil, rpcError(err)
	}
	if managedCamera == nil {
		return nil, status.Error(codes.NotFound, "camera not found")
	}

	s.NotifyUpdate()

	return &protocol.ManageCameraResponse{
		Success: true,
		Message: fmt.Sprintf("Camera %s is now managed", req.CameraId),
		Camera:  toProtoManagedCamera(managedCamera),
	}, nil
}

// UnmanageCamera implements the UnmanageCamera RPC method
func (s *DropzServer) UnmanageCamera(ctx context.Context, req *protocol.UnmanageCameraRequest) (*protocol.UnmanageCameraResponse, error) {
	if err := s.manager.UnmanageCamera(req.CameraId); err != nil {
		return nil, rpcError(err)
	}

	s.NotifyUpdate()

	return &protocol.UnmanageCameraResponse{
		Success: true,
		Message: fmt.Sprintf("Camera %s is no longer managed", req.CameraId),
	}, nil
}

// ForgetCamera implements the ForgetCamera RPC method
func (s *DropzServer) ForgetCamera(ctx context.Context, req *protocol.ForgetCameraRequest) (*protocol.ForgetCameraResponse, error) {
	if err := s.manager.ForgetCamera(req.CameraId); err != nil {
		return nil, rpcError(err)
	}

	s.NotifyUpdate()

	return &protocol.ForgetCameraResponse{
		Success: true,
		Message: "Pairing forgotten. Run Reset Connections on the camera before pairing it elsewhere",
	}, nil
}

// PairCamera implements the PairCamera RPC method
func (s *DropzServer) PairCamera(ctx context.Context, req *protocol.PairCameraRequest) (*protocol.PairCameraResponse, error) {
	managedCamera, err := s.manager.PairCamera(req.CameraId)
	if err != nil {
		return nil, rpcError(err)
	}
	if managedCamera == nil {
		return nil, status.Error(codes.NotFound, "camera not found")
	}

	s.NotifyUpdate()

	return &protocol.PairCameraResponse{
		Success: true,
		Message: fmt.Sprintf("Camera %s paired successfully", req.CameraId),
		Camera:  toProtoManagedCamera(managedCamera),
	}, nil
}

// ForceSync implements the ForceSync RPC method
func (s *DropzServer) ForceSync(ctx context.Context, req *protocol.ForceSyncRequest) (*protocol.ForceSyncResponse, error) {
	queueEntry, err := s.manager.ForceSync(req.CameraId)
	if err != nil {
		return nil, rpcError(err)
	}

	s.NotifyUpdate()

	return &protocol.ForceSyncResponse{
		Success:    true,
		Message:    fmt.Sprintf("Camera %s added to sync queue", req.CameraId),
		QueueEntry: toProtoSyncQueueEntry(queueEntry),
	}, nil
}

// CancelSync implements the CancelSync RPC method
func (s *DropzServer) CancelSync(ctx context.Context, req *protocol.CancelSyncRequest) (*protocol.CancelSyncResponse, error) {
	if err := s.manager.CancelSync(req.CameraId); err != nil {
		return nil, rpcError(err)
	}

	s.NotifyUpdate()

	return &protocol.CancelSyncResponse{
		Success: true,
		Message: fmt.Sprintf("Camera %s sync cancelled and removed from queue", req.CameraId),
	}, nil
}

// GetSyncHistory implements the GetSyncHistory RPC method
func (s *DropzServer) GetSyncHistory(ctx context.Context, req *protocol.GetSyncHistoryRequest) (*protocol.GetSyncHistoryResponse, error) {
	limit := int(req.Limit)
	if limit <= 0 {
		limit = 100
	}
	sessions := s.manager.GetSyncHistory(limit, req.CameraId)
	proto := make([]*protocol.SyncSession, len(sessions))
	for i, session := range sessions {
		proto[i] = toProtoSyncSession(session)
	}
	return &protocol.GetSyncHistoryResponse{Sessions: proto}, nil
}

// SetCameraAlias implements the SetCameraAlias RPC method
func (s *DropzServer) SetCameraAlias(ctx context.Context, req *protocol.SetCameraAliasRequest) (*protocol.SetCameraAliasResponse, error) {
	camera, err := s.manager.SetCameraAlias(req.CameraId, req.Alias)
	if err != nil {
		return nil, rpcError(err)
	}
	s.NotifyUpdate()
	return &protocol.SetCameraAliasResponse{Camera: toProtoCameraWithState(camera)}, nil
}

// GetGroups implements the GetGroups RPC method
func (s *DropzServer) GetGroups(ctx context.Context, req *protocol.GetGroupsRequest) (*protocol.GetGroupsResponse, error) {
	groups := s.manager.GetGroups()
	protoGroups := make([]*protocol.Group, len(groups))
	for i, group := range groups {
		protoGroups[i] = toProtoGroup(group)
	}
	return &protocol.GetGroupsResponse{Groups: protoGroups}, nil
}

// CreateGroup implements the CreateGroup RPC method
func (s *DropzServer) CreateGroup(ctx context.Context, req *protocol.CreateGroupRequest) (*protocol.Group, error) {
	group, err := s.manager.CreateGroup(req.Name, req.CameraIds)
	if err != nil {
		return nil, rpcError(err)
	}

	s.NotifyUpdate()
	return toProtoGroup(group), nil
}

// UpdateGroup implements the UpdateGroup RPC method
func (s *DropzServer) UpdateGroup(ctx context.Context, req *protocol.UpdateGroupRequest) (*protocol.Group, error) {
	group, err := s.manager.UpdateGroup(req.GroupId, req.Name, req.CameraIds)
	if err != nil {
		return nil, rpcError(err)
	}

	s.NotifyUpdate()
	return toProtoGroup(group), nil
}

// DeleteGroup implements the DeleteGroup RPC method
func (s *DropzServer) DeleteGroup(ctx context.Context, req *protocol.DeleteGroupRequest) (*protocol.OperationResponse, error) {
	if err := s.manager.DeleteGroup(req.GroupId); err != nil {
		return nil, rpcError(err)
	}

	s.NotifyUpdate()

	return &protocol.OperationResponse{
		Success: true,
		Message: fmt.Sprintf("Group %s deleted successfully", req.GroupId),
	}, nil
}

func toProtoGroups(groups []*model.Group) *protocol.GetGroupsResponse {
	out := make([]*protocol.Group, len(groups))
	for i, g := range groups {
		out[i] = toProtoGroup(g)
	}
	return &protocol.GetGroupsResponse{Groups: out}
}

// MoveCamerasToGroup implements the MoveCamerasToGroup RPC method
func (s *DropzServer) MoveCamerasToGroup(ctx context.Context, req *protocol.MoveCamerasToGroupRequest) (*protocol.GetGroupsResponse, error) {
	groups, err := s.manager.MoveCamerasToGroup(req.CameraIds, req.GroupId)
	if err != nil {
		return nil, rpcError(err)
	}
	s.NotifyUpdate()
	return toProtoGroups(groups), nil
}

// SetGroupSync implements the SetGroupSync RPC method
func (s *DropzServer) SetGroupSync(ctx context.Context, req *protocol.SetGroupSyncRequest) (*protocol.GetGroupsResponse, error) {
	groups, err := s.manager.SetGroupSync(req.GroupId, req.Paused, req.Exclusive)
	if err != nil {
		return nil, rpcError(err)
	}
	s.NotifyUpdate()
	return toProtoGroups(groups), nil
}

// GetVideos implements the GetVideos RPC method
func (s *DropzServer) GetVideos(ctx context.Context, req *protocol.GetVideosRequest) (*protocol.GetVideosResponse, error) {
	var startDate, endDate time.Time
	if req.StartDate != nil {
		startDate = req.StartDate.AsTime()
	}
	if req.EndDate != nil {
		endDate = req.EndDate.AsTime()
	}

	videos, totalCount, err := s.manager.GetVideosByCamera(req.CameraId, startDate, endDate, int(req.Limit), int(req.Offset))
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	protoVideos := make([]*protocol.VideoFile, len(videos))
	for i, video := range videos {
		protoVideos[i] = toProtoVideoFile(video)
	}

	return &protocol.GetVideosResponse{
		Videos:     protoVideos,
		TotalCount: int32(totalCount),
	}, nil
}

// GetVideoKeyframes implements the GetVideoKeyframes RPC method
func (s *DropzServer) GetVideoKeyframes(ctx context.Context, req *protocol.GetVideoKeyframesRequest) (*protocol.GetVideoKeyframesResponse, error) {
	keys, duration, err := s.manager.VideoKeyframes(req.VideoPath)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &protocol.GetVideoKeyframesResponse{KeyframeMs: keys, DurationMs: duration}, nil
}

// TrimVideo implements the TrimVideo RPC method
func (s *DropzServer) TrimVideo(ctx context.Context, req *protocol.TrimVideoRequest) (*protocol.TrimVideoResponse, error) {
	result, err := s.manager.TrimVideo(req.VideoPath, req.StartMs, req.EndMs)
	if err != nil {
		// Bad path or range is the caller's mistake; an ffmpeg failure is ours
		if strings.Contains(err.Error(), "ffmpeg") {
			return nil, status.Error(codes.Internal, err.Error())
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	s.NotifyUpdate()
	return &protocol.TrimVideoResponse{
		OutputPath:    result.OutputPath,
		Name:          result.Name,
		ThumbnailPath: result.ThumbnailPath,
		PreviewPath:   result.PreviewPath,
		SizeBytes:     result.SizeBytes,
		StartMs:       result.StartMs,
		EndMs:         result.EndMs,
	}, nil
}

// GetConfig implements the GetConfig RPC method
func (s *DropzServer) GetConfig(ctx context.Context, req *protocol.GetConfigRequest) (*protocol.GetConfigResponse, error) {
	config := s.manager.GetConfig()
	return &protocol.GetConfigResponse{Config: toProtoConfig(config)}, nil
}

// UpdateSetting implements the UpdateSetting RPC method
func (s *DropzServer) UpdateSetting(ctx context.Context, req *protocol.UpdateSettingRequest) (*protocol.Config, error) {
	var value interface{}
	switch req.Value.(type) {
	case *protocol.UpdateSettingRequest_BoolValue:
		value = req.GetBoolValue()
	case *protocol.UpdateSettingRequest_IntValue:
		value = req.GetIntValue()
	case *protocol.UpdateSettingRequest_StringValue:
		value = req.GetStringValue()
	default:
		return nil, status.Errorf(codes.InvalidArgument, "no value provided for setting %s", req.SettingName)
	}

	config, err := s.manager.UpdateSetting(req.SettingName, value)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	s.NotifyUpdate()
	return toProtoConfig(config), nil
}

// ResetSetting implements the ResetSetting RPC method
func (s *DropzServer) ResetSetting(ctx context.Context, req *protocol.ResetSettingRequest) (*protocol.Config, error) {
	config, err := s.manager.ResetSetting(req.SettingName)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	s.NotifyUpdate()
	return toProtoConfig(config), nil
}
