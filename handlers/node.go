package handlers

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/shatteredsilicon/ssm-managed/api"
	"github.com/shatteredsilicon/ssm-managed/models"
	"github.com/shatteredsilicon/ssm-managed/services/grafana"
	"github.com/shatteredsilicon/ssm-managed/services/mongodb"
	"github.com/shatteredsilicon/ssm-managed/services/node"
	nodeSvc "github.com/shatteredsilicon/ssm-managed/services/node"
	"github.com/shatteredsilicon/ssm-managed/services/remote"
	"github.com/shatteredsilicon/ssm-managed/services/ssm"
	"github.com/shatteredsilicon/ssm-managed/utils/logger"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// NodeServer server for node apis
type NodeServer struct {
	Node    *nodeSvc.Service
	Remote  *remote.Service
	Grafana *grafana.Client
}

// Remove removes nodes.
func (s *NodeServer) Remove(ctx context.Context, req *api.NodeRemoveRequest) (*api.NodeRemoveResponse, error) {
	name, _ := url.PathUnescape(req.Name)
	if err := s.Node.RemoveNode(ctx, name); err != nil {
		logger.Get(ctx).Errorf("remove node %s failed: %+v", name, err)
		return nil, err
	}

	var resp api.NodeRemoveResponse
	return &resp, nil
}

// RemoveService removes specify service of node
func (s *NodeServer) RemoveService(ctx context.Context, req *api.NodeRemoveServiceRequest) (*api.NodeRemoveServiceResponse, error) {
	if err := s.Node.RemoveService(ctx, req.Name, req.Id, req.Type); err != nil {
		logger.Get(ctx).Errorf("remove service %s-%s failed: %+v", req.Name, req.Type, err)
		return nil, err
	}

	var resp api.NodeRemoveServiceResponse
	return &resp, nil
}

// List returns client-added and server-added nodes
func (s *NodeServer) List(ctx context.Context, req *api.NodeListRequest) (*api.NodeListResponse, error) {
	resp := api.NodeListResponse{
		Instances: []*api.NodeInstance{},
	}

	res, err := s.Remote.ListFull(ctx)
	if err != nil {
		logger.Get(ctx).Errorf("%+v", err)
		return nil, err
	}
	resp.Instances = s.putRemoteNodes(res, resp.Instances)

	nodes, err := s.Node.GetConsulNodes(ctx)
	if err != nil {
		logger.Get(ctx).Errorf("get client nodes failed: %+v", err)
		return nil, err
	}
	resp.Instances = s.putConsulNodes(nodes, resp.Instances)

	qanNodes, err := s.Node.GetQanNodes(ctx, "", true)
	if err != nil {
		logger.Get(ctx).Errorf("get unremoved qan nodes failed: %+v", err)
		return nil, err
	}
	resp.Instances = s.putQanNodes(qanNodes, resp.Instances)

	promNodes, err := s.Node.GetPrometheusNodes(ctx)
	if err != nil {
		logger.Get(ctx).Errorf("get unremoved prometheus nodes failed: %+v", err)
		return nil, err
	}
	resp.Instances = s.putPrometheusNodes(promNodes, resp.Instances)

	instances := make([]string, len(resp.Instances))
	for i := range resp.Instances {
		instances[i] = resp.Instances[i].Name
	}
	if healthAlertsStateMap, err := s.Grafana.HealthAlertsStateMap(ctx, instances...); err != nil {
		logger.Get(ctx).Errorf("get health alerts enabled map failed: %+v", err)
	} else {
		for i := range resp.Instances {
			resp.Instances[i].HealthAlertsStatus = healthAlertsStateMap[resp.Instances[i].Name]
		}
	}

	return &resp, nil
}

func (s *NodeServer) putRemoteNodes(nodes []remote.FullInstance, respNodes []*api.NodeInstance) []*api.NodeInstance {
	for _, db := range nodes {
		services := make([]*api.NodeInstanceService, len(db.Service.Agents))
		for i, agent := range db.Service.Agents {
			services[i] = &api.NodeInstanceService{
				Id:            uint32(db.Service.ID),
				Type:          string(agent.Type),
				Region:        db.Node.Region,
				Engine:        *db.Service.Engine,
				EngineVersion: *db.Service.EngineVersion,
			}
			if db.Service.Port != nil {
				services[i].Port = uint32(*db.Service.Port)
			}
			if db.Service.Type == models.MongoDBServiceType {
				mongoOpts, _ := mongodb.GetClientOpts(*db.Service.Address)
				services[i].Address = strings.Join(mongoOpts.Hosts, ",")
			} else {
				services[i].Address = *db.Service.Address
			}
		}

		found := false
		for i := range respNodes {
			if respNodes[i].Name == db.Node.Name {
				respNodes[i].Services = append(respNodes[i].Services, services...)
				found = true
				break
			}
		}
		if found {
			continue
		}

		respNodes = append(respNodes, &api.NodeInstance{
			Name:     db.Node.Name,
			Services: services,
		})
	}
	return respNodes
}

func (s *NodeServer) putConsulNodes(nodes []node.ClientNode, respNodes []*api.NodeInstance) []*api.NodeInstance {
	for _, node := range nodes {
		if len(node.Services) == 0 {
			continue
		}

		services := make([]*api.NodeInstanceService, len(node.Services))
		for i, service := range node.Services {
			services[i] = &api.NodeInstanceService{
				Type:          service.Name,
				Address:       service.Address,
				Port:          uint32(service.Port),
				Region:        service.Region,
				Engine:        service.Distro,
				EngineVersion: service.Version,
			}
		}

		found := false
		for i := range respNodes {
			if respNodes[i].Name == node.Name {
				respNodes[i].Services = append(respNodes[i].Services, services...)
				found = true
				break
			}
		}
		if found {
			continue
		}

		respNodes = append(respNodes, &api.NodeInstance{
			Name:     node.Name,
			Services: services,
		})
	}
	return respNodes
}

func (s *NodeServer) putQanNodes(nodes []ssm.UnremovedNode, respNodes []*api.NodeInstance) []*api.NodeInstance {
	for _, node := range nodes {
		if node.Name == string(models.SSMServerNodeType) { // server itself
			continue
		}

		nis := api.NodeInstanceService{State: s.Node.GetInstanceServiceState(node.LatestDataStartTs)}
		if node.OSName == string(models.SSMServerNodeType) {
			nis.Region = string(models.RemoteNodeRegion)
			nis.Type = string(models.QanAgentAgentType)
		} else {
			nis.Region = string(models.ClientNodeRegion)
			nis.Type = string(models.ClientMySQLQanAgentAgentType)
			if node.SubsystemID == ssm.SubsystemMongo {
				nis.Type = string(models.ClientMongoDBQanAgentAgentType)
			} else if node.SubsystemID == ssm.SubsystemPostgreSQL {
				nis.Type = string(models.ClientPostgresQanAgentAgentType)
			}
		}

		exists := false
		for i := range respNodes {
			if respNodes[i].Name != node.Name {
				continue
			}

			serviceExists := false
			for _, service := range respNodes[i].Services {
				if node.SubsystemID == ssm.SubsystemMySQL && (service.Type == string(models.QanAgentAgentType) ||
					service.Type == string(models.ClientMySQLQanAgentAgentType)) {
					service.State = nis.State
					serviceExists = true
					break
				} else if node.SubsystemID == ssm.SubsystemMongo && (service.Type == string(models.QanAgentAgentType) ||
					service.Type == string(models.ClientMongoDBQanAgentAgentType)) {
					service.State = nis.State
					serviceExists = true
					break
				} else if node.SubsystemID == ssm.SubsystemPostgreSQL && (service.Type == string(models.QanAgentAgentType) ||
					service.Type == string(models.ClientPostgresQanAgentAgentType)) {
					service.State = nis.State
					serviceExists = true
					break
				}
			}

			if !serviceExists {
				respNodes[i].Services = append(respNodes[i].Services, &nis)
			}

			exists = true
			break
		}

		if exists { // already recorded
			continue
		}

		respNodes = append(respNodes, &api.NodeInstance{
			Name:     node.Name,
			Services: []*api.NodeInstanceService{&nis},
		})
	}

	return respNodes
}

func (s *NodeServer) putPrometheusNodes(nodes []node.PrometheusNodeService, respNodes []*api.NodeInstance) []*api.NodeInstance {
	for _, node := range nodes {
		if node.Name == string(models.SSMServerNodeType) { // server itself
			continue
		}

		addressParts := strings.Split(node.Endpoint, ":")
		nis := api.NodeInstanceService{
			Type:    string(node.Type),
			Region:  s.Node.GetRegionFromAgentType(node.Type),
			Address: addressParts[0],
			State:   uint32(node.State),
		}
		if len(addressParts) > 1 {
			port, _ := strconv.Atoi(addressParts[1])
			nis.Port = uint32(port)
		}

		exists := false
		for i := range respNodes {
			if respNodes[i].Name != node.Name {
				continue
			}

			serviceExists := false
			for _, service := range respNodes[i].Services {
				if service.Type == nis.Type {
					serviceExists = true
					service.State = nis.State
					break
				}
			}

			if !serviceExists {
				respNodes[i].Services = append(respNodes[i].Services, &nis)
			}

			exists = true
			break
		}

		if exists { // already recorded
			continue
		}

		respNodes = append(respNodes, &api.NodeInstance{
			Name:     node.Name,
			Services: []*api.NodeInstanceService{&nis},
		})
	}

	return respNodes
}

func (s *NodeServer) UpdateHealthAlerts(ctx context.Context, req *api.HealthAlertsUpdateRequest) (*api.HealthAlertsUpdateResponse, error) {
	var resp api.HealthAlertsUpdateResponse

	if req.Enabled == nil {
		return &resp, nil
	}

	stateMap, err := s.Grafana.HealthAlertsStateMap(ctx, req.Name)
	if err != nil {
		return nil, err
	}

	if req.Enabled.Value {
		var categories []string
		if req.Category != "" {
			categories = []string{req.Category}
			if req.Category != grafana.AlertRuleCategorySystem && stateMap[req.Name] != nil && stateMap[req.Name][grafana.AlertRuleCategorySystem] == grafana.AlertRuleStatusDisabled {
				categories = []string{grafana.AlertRuleCategorySystem, req.Category}
			}
		}

		if err := s.Grafana.EnableHealthAlerts(ctx, req.Name, categories...); err != nil {
			return nil, err
		}
	} else {
		var categories []string
		if req.Category != "" {
			categories = []string{req.Category}
			if req.Category != grafana.AlertRuleCategorySystem && slices.IndexFunc(slices.Collect(maps.Keys(stateMap[req.Name])), func(c string) bool {
				return c != req.Category && c != grafana.AlertRuleCategorySystem && stateMap[req.Name][c] != grafana.AlertRuleStatusDisabled
			}) == -1 {
				categories = []string{grafana.AlertRuleCategorySystem, req.Category}
			}
		}

		if err := s.Grafana.DisableHealthAlerts(ctx, req.Name, categories...); err != nil {
			return nil, err
		}
	}

	return &resp, nil
}

func (s *NodeServer) AddToolReport(ctx context.Context, req *api.AddToolReportRequest) (*api.AddToolReportResponse, error) {
	var resp api.AddToolReportResponse

	if err := s.Node.AddToolReport(ctx, req.NodeName, req.Ts.AsTime(), req.Type, req.Payload); err != nil {
		logger.Get(ctx).Errorf("failed to add tool report: %+v", err)
		return nil, err
	}

	return &resp, nil
}

func (s *NodeServer) GetToolReport(ctx context.Context, req *api.GetToolReportRequest) (*api.GetToolReportResponse, error) {
	if req.Type == "" {
		return nil, fmt.Errorf("type must be specified")
	}

	toolReport, err := s.Node.GetToolReport(ctx, req.NodeName, req.Type)
	if err != nil {
		logger.Get(ctx).Errorf("failed to get tool report: %+v", err)
		return nil, err
	}

	if toolReport == nil {
		return nil, nil
	}

	return &api.GetToolReportResponse{
		InstanceName: toolReport.InstanceName,
		Ts:           timestamppb.New(toolReport.Ts),
		Type:         toolReport.Type,
		Payload:      toolReport.Payload,
	}, nil
}
