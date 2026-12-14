// ssm-managed
// Copyright (C) 2026 Shattered Silicon
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.

// Package ssm contains business logic of working with SSM agents and data on SSM Server node.
package ssm

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/AlekSi/pointer"
	servicelib "github.com/percona/kardianos-service"
	"github.com/pkg/errors"
	"github.com/shatteredsilicon/ssm/proto"
	"github.com/shatteredsilicon/ssm/proto/config"
	"github.com/sirupsen/logrus"

	"github.com/shatteredsilicon/ssm-managed/models"
	"github.com/shatteredsilicon/ssm-managed/services"
	"github.com/shatteredsilicon/ssm-managed/utils/logger"
)

const (
	// RDSSlowlogCollectFrom CollectFrom of rds slow log
	RDSSlowlogCollectFrom = "rds-slowlog"
	// SlowlogCollectFrom CollectFrom of slow log
	SlowlogCollectFrom = "slowlog"
	// PerfschemaCollectFrom CollectFrom of performance schema
	PerfschemaCollectFrom = "perfschema"
	// PerfschemaCollectFrom CollectFrom of table
	TableCollectFrom = "table"
	// RDSLogfileCollectForm CollectFrom of rds log file
	RDSLogfileCollectForm = "rds-logfile"
)

// QAN subsystem types
const (
	SubsystemOS = iota + 1
	SubsystemAgent
	SubsystemMySQL
	SubsystemMongo
	SubsystemPostgreSQL
)

// QANCommandError for errors returned by QAN API
type QANCommandError error

var ErrDuplicateQANInstance error = errors.Errorf("duplicated QAN instance")

// zero time of QAN database
var qanDeletedTimeZero = time.Unix(1, 0)

type Service struct {
	baseDir    string
	supervisor services.Supervisor
	qanAPI     *http.Client
	db         *sql.DB
}

func NewService(ctx context.Context, baseDir string, supervisor services.Supervisor, db *sql.DB) (*Service, error) {
	svc := &Service{
		baseDir:    baseDir,
		supervisor: supervisor,
		qanAPI:     new(http.Client),
		db:         db,
	}

	return svc, nil
}

// qanAgentConfigPath returns agent.conf file path.
func (svc *Service) qanAgentConfigPath() string {
	return filepath.Join(svc.baseDir, "config", "agent.conf")
}

// ensureQANAgentIsRegistered registers a single qan-agent instance on SSM Server node in QAN.
// It does not re-register or change configuration if agent is already registered.
// QAN API URL is always returned when no error is encountered.
func (svc *Service) ensureQANAgentIsRegistered(ctx context.Context) (*url.URL, error) {
	qanURL, err := getQanURL(ctx)
	if err != nil {
		return nil, err
	}

	l := logger.Get(ctx).WithField("component", "qan")

	// do not change anything if qan-agent is already registered
	path := svc.qanAgentConfigPath()
	if _, err = os.Stat(path); err == nil {
		l.Debugf("qan-agent already registered (%s exists).", path)
		return qanURL, nil
	}

	path = filepath.Join(svc.baseDir, "bin", "ssm-qan-agent-installer")
	args := []string{"-debug", "-hostname=ssm-server"}

	if qanURL.User != nil && qanURL.User.Username() != "" {
		args = append(args, "-server-user="+qanURL.User.Username())
		pass, _ := qanURL.User.Password()
		args = append(args, "-server-pass="+pass)
	}

	args = append(args, qanURL.String()) // full URL, with username and password (yes, again! that's how installer is written)
	cmd := exec.Command(path, args...)
	l.Debug(strings.Join(cmd.Args, " "))
	b, err := cmd.CombinedOutput()

	if err != nil {
		l.Infof("%s", b)
		return nil, errors.Wrap(err, "failed to register qan-agent")
	}

	l.Debugf("%s", b)

	// set logging level - very useful for debugging
	logLevel := "info"
	if l.Level == logrus.DebugLevel {
		logLevel = "debug"
	}

	path = filepath.Join(svc.baseDir, "config", "log.conf")

	if err = ioutil.WriteFile(path, []byte(fmt.Sprintf(`{"Level":%q,"Offline":"false"}`, logLevel)), 0666); err != nil {
		return nil, errors.Wrap(err, "failed to write log.conf")
	}

	return qanURL, nil
}

// ensureQANAgentRuns checks qan-agent process status and starts it if it is not configured or down.
func (svc *Service) ensureQANAgentRuns(ctx context.Context, nameForSupervisor string, port uint16) error {
	err := svc.supervisor.Status(ctx, nameForSupervisor)
	if err != nil {
		// error can also mean that service status can't be determined, so we always stop it first
		err = svc.supervisor.Stop(ctx, nameForSupervisor)
		if err != nil {
			logger.Get(ctx).WithField("component", "qan").Warn(err)
		}

		config := &servicelib.Config{
			Name:        nameForSupervisor,
			DisplayName: nameForSupervisor,
			Description: nameForSupervisor,
			Executable:  filepath.Join(svc.baseDir, "bin", "ssm-qan-agent"),
			Arguments: []string{
				fmt.Sprintf("-listen=127.0.0.1:%d", port),
			},
		}
		err = svc.supervisor.Start(ctx, config)
	}

	return err
}

// Restore ensures that agent is registered and running.
func (svc *Service) RestoreQAN(
	ctx context.Context,
	nameForSupervisor string,
	agent models.QanAgentWithSubsystem,
	defaultConfig config.QAN,
) error {
	l := logger.Get(ctx).WithField("component", "qan")

	_, _, err := svc.restoreConfigs(ctx, agent, defaultConfig)
	if err != nil {
		l.Infof("restoreConfigs err: %v", err)
		return err
	}

	if err := svc.ensureQANAgentRuns(ctx, nameForSupervisor, *agent.ListenPort); err != nil {
		return errors.WithStack(err)
	}

	return nil
}

func (svc *Service) restoreConfigs(
	ctx context.Context,
	agent models.QanAgentWithSubsystem,
	defaultConfig config.QAN,
) (*proto.Instance, *proto.Instance, error) {
	l := logger.Get(ctx).WithField("component", "qan")

	qanURL, err := getQanURL(ctx)
	if err != nil {
		l.Infof("getQanURL err: %v", err)
		return nil, nil, err
	}

	// restore mysql instance.
	instances, err := svc.getInstances(ctx, qanURL)
	if err != nil {
		l.Infof("getInstances err: %v", err)
		return nil, nil, errors.Wrap(err, "failed to get MySQL instance by UUID")
	}

	var (
		osInstance    proto.Instance
		agentInstance proto.Instance
		dbInstance    proto.Instance
	)

	// look for db instance
	for _, inst := range instances {
		if inst.UUID == *agent.QANDBInstanceUUID {
			dbInstance = inst
			break
		}
	}

	// fix qan agent type if it doesn't match
	updateDBInstanceCfg := false
	if dbInstance.Subsystem != "" && dbInstance.Subsystem != agent.Subsystem {
		dbInstance.Subsystem = agent.Subsystem
		if err = svc.updateInstance(ctx, qanURL, &dbInstance); err != nil {
			return nil, nil, errors.Wrap(err, "failed to update QAN instance by UUID")
		}
		updateDBInstanceCfg = true
	}

	// look for related agent and os instances
	for _, inst := range instances {
		if inst.UUID == dbInstance.ParentUUID && inst.Subsystem == "os" {
			osInstance = inst
		}

		if inst.ParentUUID == dbInstance.ParentUUID && inst.Subsystem == "agent" {
			agentInstance = inst
		}
	}

	path := filepath.Join(svc.baseDir, "instance")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		_ = os.Mkdir(path, 0750)
	}

	// restore db instance.
	path = filepath.Join(svc.baseDir, "instance", fmt.Sprintf("%s.json", dbInstance.UUID))
	if _, err := os.Stat(path); os.IsNotExist(err) || updateDBInstanceCfg {
		if agent.ServicePassword != nil {
			dbInstance.DSN = strings.Replace(dbInstance.DSN, "***", *agent.ServicePassword, 1)
		}
		dbInstance.DSN = fmt.Sprintf("%s/?timeout=5s&tls=preferred", dbInstance.DSN)
		dbInstanceJSON, err := json.MarshalIndent(dbInstance, "", "    ")

		if err != nil {
			return nil, nil, errors.WithStack(err)
		}

		if err = os.WriteFile(path, dbInstanceJSON, 0666); err != nil {
			return nil, nil, errors.Wrapf(err, "failed to write %s", path)
		}

		l.Infof("restored dbInstance: %s.", path)
	}

	// restore OS instance.
	path = filepath.Join(svc.baseDir, "instance", fmt.Sprintf("%s.json", osInstance.UUID))
	if _, err := os.Stat(path); os.IsNotExist(err) {
		osInstanceJSON, err := json.MarshalIndent(osInstance, "", "    ")

		if err != nil {
			return nil, nil, errors.WithStack(err)
		}

		if err = os.WriteFile(path, osInstanceJSON, 0666); err != nil {
			return nil, nil, errors.Wrapf(err, "failed to write %s", path)
		}

		l.Infof("restored osInstance: %s.", path)
	}

	// restore Agent instance.
	path = filepath.Join(svc.baseDir, "instance", fmt.Sprintf("%s.json", agentInstance.UUID))
	if _, err := os.Stat(path); os.IsNotExist(err) {
		agentInstanceJSON, err := json.MarshalIndent(agentInstance, "", "    ")

		if err != nil {
			return nil, nil, errors.WithStack(err)
		}

		if err = os.WriteFile(path, agentInstanceJSON, 0666); err != nil {
			return nil, nil, errors.Wrapf(err, "failed to write %s", path)
		}

		l.Infof("restored agentInstance: %s.", path)
	}

	path = filepath.Join(svc.baseDir, "config")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		_ = os.Mkdir(path, 0750)
	}

	path = filepath.Join(svc.baseDir, "config", "agent.conf")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		serverUser := "ssm"
		if os.Getenv("SERVER_USER") != "" {
			serverUser = os.Getenv("SERVER_USER")
		}

		agentConf := struct {
			UUID           string `json:"UUID"`
			APIHostname    string `json:"ApiHostname"`
			APIPath        string `json:"ApiPath"`
			ServerUser     string `json:"ServerUser"`
			ServerPassword string `json:"ServerPassword,omitempty"`
			ManagedAPIPath string `json:"ManagedAPIPath"`
		}{
			agentInstance.UUID,
			"127.0.0.1",
			"/qan-api/",
			serverUser,
			os.Getenv("SERVER_PASSWORD"),
			"managed",
		}

		b, err := json.Marshal(agentConf)
		if err != nil {
			return nil, nil, errors.Wrap(err, "failed to Marshal agent.conf")
		}

		if err = os.WriteFile(path, b, 0666); err != nil {
			return nil, nil, errors.Wrap(err, "failed to write agent.conf")
		}

		l.Infof("restored agent config: %s.", path)
	}

	path = filepath.Join(svc.baseDir, "config", "log.conf")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err = os.WriteFile(path, []byte(`{"Level":"info","Offline":"false"}`), 0666); err != nil {
			return nil, nil, errors.Wrapf(err, "failed to write %s", path)
		}

		l.Infof("restored log config: %s.", path)
	}

	path = filepath.Join(svc.baseDir, "config", fmt.Sprintf("qan-%s.conf", dbInstance.UUID))
	if _, err := os.Stat(path); os.IsNotExist(err) {
		qanConfig, err := svc.getQANConfig(ctx, qanURL, dbInstance.UUID)
		if err != nil {
			return nil, nil, errors.Wrap(err, "failed to get qan config from QAN API")
		}

		if qanConfig == nil {
			exampleQueries := true
			c := config.QAN{
				UUID:           dbInstance.UUID,
				CollectFrom:    defaultConfig.CollectFrom,
				Interval:       60,
				ExampleQueries: &exampleQueries,
				FilterAllow:    defaultConfig.FilterAllow,
			}
			if os.Getenv("QAN_FILTER_OMIT") != "" {
				c.FilterOmit = strings.Split(os.Getenv("QAN_FILTER_OMIT"), ",")
			}
			cBytes, _ := json.Marshal(c)
			qanConfig = &config.RunningQAN{
				AgentUUID:     agentInstance.UUID,
				SetConfig:     string(cBytes),
				RunningConfig: string(cBytes),
			}
		}

		if err = os.WriteFile(path, []byte(qanConfig.RunningConfig), 0666); err != nil {
			return nil, nil, errors.Wrapf(err, "failed to write %s", path)
		}

		l.Infof("restored qan config: %s.", path)
	}

	return &agentInstance, &dbInstance, nil
}

// getInstances returns all instances from the QAN API.
func (svc *Service) getInstances(ctx context.Context, qanURL *url.URL) ([]proto.Instance, error) {
	url := *qanURL
	// url.Path = path.Join(url.Path, "instances", UUID)
	url.Path = path.Join(url.Path, "instances")
	req, err := http.NewRequest("GET", url.String(), nil)

	if err != nil {
		return nil, errors.WithStack(err)
	}

	rb, _ := httputil.DumpRequestOut(req, true)
	logger.Get(ctx).WithField("component", "qan").Debugf("UUID request:\n\n%s\n", rb)

	resp, err := svc.qanAPI.Do(req)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	defer resp.Body.Close()

	rb, _ = httputil.DumpResponse(resp, true)

	if resp.StatusCode != 200 {
		logger.Get(ctx).WithField("component", "qan").Errorf("UUID response:\n\n%s\n", rb)
		return nil, errors.Errorf("unexpected QAN response status code %d", resp.StatusCode)
	}

	logger.Get(ctx).WithField("component", "qan").Debugf("UUID response:\n\n%s\n", rb)

	var instances []proto.Instance
	if err = json.NewDecoder(resp.Body).Decode(&instances); err != nil {
		return nil, errors.WithStack(err)
	}

	return instances, nil
}

// getAgentUUID returns agent UUID from the qan-agent configuration file.
func (svc *Service) GetAgentUUID() (string, error) {
	path := svc.qanAgentConfigPath()
	f, err := os.Open(path)

	if err != nil {
		return "", errors.WithStack(err)
	}
	defer f.Close()

	var cfg config.Agent
	if err = json.NewDecoder(f).Decode(&cfg); err != nil {
		return "", errors.WithStack(err)
	}

	if cfg.UUID == "" {
		err = errors.Errorf("missing agent UUID in configuration file %s", path)
	}

	return cfg.UUID, err
}

// getOSUUID returns OS UUID from the QAN API.
func (svc *Service) getOSUUID(ctx context.Context, qanURL *url.URL, agentUUID string) (string, error) {
	url := *qanURL
	url.Path = path.Join(url.Path, "instances", agentUUID)
	req, err := http.NewRequest("GET", url.String(), nil)

	if err != nil {
		return "", errors.WithStack(err)
	}

	rb, _ := httputil.DumpRequestOut(req, true)
	logger.Get(ctx).WithField("component", "qan").Debugf("getOSUUID request:\n\n%s\n", rb)

	resp, err := svc.qanAPI.Do(req)
	if err != nil {
		return "", errors.WithStack(err)
	}
	defer resp.Body.Close()

	rb, _ = httputil.DumpResponse(resp, true)

	if resp.StatusCode != 200 {
		logger.Get(ctx).WithField("component", "qan").Errorf("getOSUUID response:\n\n%s\n", rb)
		return "", errors.Errorf("unexpected QAN response status code %d", resp.StatusCode)
	}

	logger.Get(ctx).WithField("component", "qan").Debugf("getOSUUID response:\n\n%s\n", rb)

	var instance proto.Instance
	if err = json.NewDecoder(resp.Body).Decode(&instance); err != nil {
		return "", errors.WithStack(err)
	}

	return instance.ParentUUID, nil
}

// addInstanceToServer adds instance to QAN API.
// If successful, instance's UUID field will be set.
func (svc *Service) addInstanceToServer(ctx context.Context, qanURL *url.URL, instance *proto.Instance) error {
	b, err := json.Marshal(instance)
	if err != nil {
		return errors.WithStack(err)
	}

	url := *qanURL
	url.Path = path.Join(url.Path, "instances")
	req, err := http.NewRequest("POST", url.String(), bytes.NewReader(b))

	if err != nil {
		return errors.WithStack(err)
	}

	req.Header.Set("Content-Type", "application/json")
	rb, _ := httputil.DumpRequestOut(req, true)
	logger.Get(ctx).WithField("component", "qan").Debugf("addInstanceToServer request:\n\n%s\n", rb)

	resp, err := svc.qanAPI.Do(req)
	if err != nil {
		return errors.WithStack(err)
	}
	defer resp.Body.Close()

	rb, _ = httputil.DumpResponse(resp, true)

	if resp.StatusCode == http.StatusConflict {
		logger.Get(ctx).WithField("component", "qan").Errorf("addInstanceToServer response:\n\n%s\n", rb)
		return ErrDuplicateQANInstance
	}

	if resp.StatusCode != 201 {
		logger.Get(ctx).WithField("component", "qan").Errorf("addInstanceToServer response:\n\n%s\n", rb)
		return errors.Errorf("unexpected QAN response status code %d", resp.StatusCode)
	}

	logger.Get(ctx).WithField("component", "qan").Debugf("addInstanceToServer response:\n\n%s\n", rb)

	// Response Location header looks like this: http://127.0.0.1/qan-api/instances/6cea8824082d4ade682b94109664e6a9
	// Extract UUID directly from it instead of following it.
	parts := strings.Split(resp.Header.Get("Location"), "/")
	instance.UUID = parts[len(parts)-1]

	return nil
}

func (svc *Service) updateInstance(ctx context.Context, qanURL *url.URL, instance *proto.Instance) error {
	b, err := json.Marshal(instance)
	if err != nil {
		return errors.WithStack(err)
	}

	url := *qanURL
	url.Path = path.Join(url.Path, "instances", instance.UUID)
	req, err := http.NewRequest("PUT", url.String(), bytes.NewReader(b))

	if err != nil {
		return errors.WithStack(err)
	}

	req.Header.Set("Content-Type", "application/json")
	rb, _ := httputil.DumpRequestOut(req, true)
	logger.Get(ctx).WithField("component", "qan").Debugf("updateInstance request:\n\n%s\n", rb)

	resp, err := svc.qanAPI.Do(req)
	if err != nil {
		return errors.WithStack(err)
	}
	defer resp.Body.Close()

	rb, _ = httputil.DumpResponse(resp, true)

	if resp.StatusCode != http.StatusNoContent {
		logger.Get(ctx).WithField("component", "qan").Errorf("updateInstance response:\n\n%s\n", rb)
		return errors.Errorf("unexpected QAN response status code %d", resp.StatusCode)
	}

	logger.Get(ctx).WithField("component", "qan").Debugf("updateInstance response:\n\n%s\n", rb)

	return nil
}

// removeInstanceFromServer removes instance from QAN API.
func (svc *Service) removeInstanceFromServer(ctx context.Context, qanURL *url.URL, uuid string, tail ...string) error {
	url := *qanURL
	url.Path = path.Join(append([]string{url.Path, "instances", uuid}, tail...)...)

	req, err := http.NewRequest("DELETE", url.String(), nil)

	if err != nil {
		return errors.WithStack(err)
	}

	rb, _ := httputil.DumpRequestOut(req, true)
	logger.Get(ctx).WithField("component", "qan").Debugf("removeInstanceFromServer request:\n\n%s\n", rb)

	resp, err := svc.qanAPI.Do(req)
	if err != nil {
		return errors.WithStack(err)
	}
	defer resp.Body.Close()

	rb, _ = httputil.DumpResponse(resp, true)

	if resp.StatusCode != 204 {
		logger.Get(ctx).WithField("component", "qan").Errorf("removeInstanceFromServer response:\n\n%s\n", rb)
		return errors.Errorf("unexpected QAN response status code %d", resp.StatusCode)
	}

	logger.Get(ctx).WithField("component", "qan").Debugf("removeInstanceFromServer response:\n\n%s\n", rb)

	return nil
}

func (svc *Service) sendQANCommand(ctx context.Context, qanURL *url.URL, agentUUID string, command string, data []byte) error {
	cmd := proto.Cmd{
		User:      "ssm-managed",
		AgentUUID: agentUUID,
		Service:   "qan",
		Cmd:       command,
		Data:      data,
	}

	b, err := json.Marshal(cmd)
	if err != nil {
		return errors.WithStack(err)
	}

	// Send the command to the API which relays it to the agent, then relays the agent's reply back to here.
	// It takes a few seconds for agent to connect to QAN API once it is started via service manager.
	// QAN API fails to start/stop unconnected agent for QAN, so we retry the request when getting 404 response.
	const attempts = 10

	url := *qanURL
	url.Path = path.Join(url.Path, "agents", agentUUID, "cmd")

	for i := 0; i < attempts; i++ {
		req, err := http.NewRequest("PUT", url.String(), bytes.NewReader(b))
		if err != nil {
			return errors.WithStack(err)
		}

		req.Header.Set("Content-Type", "application/json")
		rb, _ := httputil.DumpRequestOut(req, true)
		logger.Get(ctx).WithField("component", "qan").Debugf("sendQANCommand request:\n\n%s\n", rb)

		resp, err := svc.qanAPI.Do(req)
		if err != nil {
			return errors.WithStack(err)
		}

		rb, _ = httputil.DumpResponse(resp, true)
		resp.Body.Close()

		if resp.StatusCode == 200 {
			logger.Get(ctx).WithField("component", "qan").Debugf("sendQANCommand response:\n\n%s\n", rb)
			return nil
		}

		if resp.StatusCode == 404 {
			logger.Get(ctx).WithField("component", "qan").Debugf("sendQANCommand response:\n\n%s\n", rb)
			time.Sleep(time.Second)

			continue
		}

		logger.Get(ctx).WithField("component", "qan").Errorf("sendQANCommand response:\n\n%s\n", rb)

		return errors.Errorf("%s: unexpected QAN API response status code %d", command, resp.StatusCode)
	}

	return errors.Errorf("%s: failed to send command after %d attempts", command, attempts)
}

// AddQAN adds instance to QAN, configuring and enabling it.
// It sets instance UUID to qanAgent.QANDBInstanceUUID.
func (svc *Service) AddQAN(
	ctx context.Context,
	nodeName string,
	subsystem string,
	dsn string,
	engineVersion string,
	qanAgent *models.QanAgent,
	defaultConfig config.QAN,
	updateOnConflict bool,
) error {
	qanURL, err := svc.ensureQANAgentIsRegistered(ctx)
	if err != nil {
		return err
	}

	agentUUID, err := svc.GetAgentUUID()
	if err != nil {
		return err
	}

	osUUID, err := svc.getOSUUID(ctx, qanURL, agentUUID)
	if err != nil {
		return err
	}

	instance := &proto.Instance{
		Subsystem:  subsystem,
		ParentUUID: osUUID,
		Name:       nodeName,
		DSN:        sanitizeDSN(dsn),
		Version:    engineVersion,
		Deleted:    qanDeletedTimeZero,
	}
	if err = svc.addInstanceToServer(ctx, qanURL, instance); err == ErrDuplicateQANInstance && updateOnConflict {
		if instances, err := svc.getInstances(ctx, qanURL); err != nil {
			return err
		} else {
			for _, inst := range instances {
				if inst.Name == instance.Name && inst.Subsystem == instance.Subsystem {
					instance.UUID = inst.UUID
					break
				}
			}
		}
		if err = svc.updateInstance(ctx, qanURL, instance); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	qanAgent.QANDBInstanceUUID = pointer.ToString(instance.UUID)

	// we need real DSN (with password) for qan-agent to work, and it seems to be the only way to pass it
	path := filepath.Join(svc.baseDir, "instance", fmt.Sprintf("%s.json", instance.UUID))
	instance.DSN = dsn

	b, err := json.MarshalIndent(instance, "", "    ")
	if err != nil {
		return errors.WithStack(err)
	}

	if err = ioutil.WriteFile(path, b, 0666); err != nil {
		return errors.WithStack(err)
	}

	if err = svc.ensureQANAgentRuns(ctx, models.NameForSupervisor(qanAgent.Type, *qanAgent.ListenPort), *qanAgent.ListenPort); err != nil {
		return err
	}

	command := "StartTool"
	exampleQueries := true
	config := config.QAN{
		UUID:           instance.UUID,
		CollectFrom:    defaultConfig.CollectFrom,
		Interval:       60,
		ExampleQueries: &exampleQueries,
		FilterAllow:    defaultConfig.FilterAllow,
	}
	if os.Getenv("QAN_FILTER_OMIT") != "" {
		config.FilterOmit = strings.Split(os.Getenv("QAN_FILTER_OMIT"), ",")
	}

	b, err = json.Marshal(config)
	if err != nil {
		return errors.WithStack(err)
	}

	logger.Get(ctx).WithField("component", "qan").Debugf("%s %s %s", agentUUID, command, b)

	return svc.sendQANCommand(ctx, qanURL, agentUUID, command, b)
}

func (svc *Service) RemoveQAN(ctx context.Context, qanAgent *models.QanAgent, softRemove bool) error {
	qanURL, err := svc.ensureQANAgentIsRegistered(ctx)
	if err != nil {
		return err
	}

	// agent should be running to remove instance from it
	if err = svc.ensureQANAgentRuns(ctx, models.NameForSupervisor(qanAgent.Type, *qanAgent.ListenPort), *qanAgent.ListenPort); err != nil {
		return err
	}

	agentUUID, err := svc.GetAgentUUID()
	if err != nil {
		return err
	}

	command := "StopTool"
	b := []byte(*qanAgent.QANDBInstanceUUID)
	if softRemove {
		b, _ = json.Marshal(struct {
			UUID       string `json:"uuid"`
			SoftRemove bool   `json:"soft_remove"`
		}{
			UUID:       *qanAgent.QANDBInstanceUUID,
			SoftRemove: true,
		})
	}
	logger.Get(ctx).WithField("component", "qan").Debugf("%s %s %s", agentUUID, command, b)

	if err = svc.sendQANCommand(ctx, qanURL, agentUUID, command, b); err != nil {
		return err
	}

	// we do not stop qan-agent even if it has zero MySQL instances now - to be safe
	return svc.removeInstanceFromServer(ctx, qanURL, *qanAgent.QANDBInstanceUUID)
}

// RemoveClientQAN remove client-added qan
func (svc *Service) RemoveClientQAN(ctx context.Context, agentID, instanceID string) error {
	qanURL, err := svc.ensureQANAgentIsRegistered(ctx)
	if err != nil {
		return err
	}

	if err = svc.removeInstanceFromServer(ctx, qanURL, instanceID); err != nil {
		return err
	}

	command := "StopTool"
	b := []byte(instanceID)

	if err = svc.sendQANCommand(ctx, qanURL, agentID, command, b); err != nil {
		logger.Get(ctx).WithField("error", err).WithField("component", "qan").Errorf("sendQANCommand %s %s %s %s", agentID, instanceID, command, b)
	}

	return nil
}

// RemoveQANData remove qan data
func (svc *Service) RemoveQANData(ctx context.Context, instanceID string) error {
	qanURL, err := svc.ensureQANAgentIsRegistered(ctx)
	if err != nil {
		return err
	}

	return svc.removeInstanceFromServer(ctx, qanURL, instanceID, "data")
}

// GetAgentUUIDFromDB get unremoved agent uuid from QAN database
func (svc *Service) GetAgentUUIDFromDB(ctx context.Context, clientName string, subsystem int) (string, error) {
	rows, err := svc.db.Query(`
SELECT ins1.created, ins1.deleted, ins2.uuid
FROM instances ins1
JOIN instances ins2 ON ins1.parent_uuid = ins2.parent_uuid
WHERE ins2.subsystem_id = ? AND ins1.name = ? AND ins1.subsystem_id = ?
`, SubsystemAgent, clientName, subsystem)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var lastestCreated time.Time
	var lastestAgentUUID string
	for rows.Next() {
		var createdAt time.Time
		var deletedAt sql.NullTime
		var agentUUID string
		err = rows.Scan(&createdAt, &deletedAt, &agentUUID)
		if err != nil {
			return "", err
		}

		if !deletedAt.Valid || deletedAt.Time.IsZero() || deletedAt.Time.Equal(qanDeletedTimeZero) {
			return agentUUID, nil
		}

		if createdAt.After(lastestCreated) {
			lastestCreated = createdAt
			lastestAgentUUID = agentUUID
		}
	}

	return lastestAgentUUID, nil
}

// UnremovedNode unremoved node structure
type UnremovedNode struct {
	Name              string
	InstanceUUID      string
	SubsystemID       int
	OSName            string
	LatestDataStartTs time.Time
}

// GetUnremovedNodes returns unremoved nodes,
// returns nil error if they don't exist
func (svc *Service) GetUnremovedNodes(ctx context.Context, instanceName string, checkData bool) ([]UnremovedNode, error) {
	var nodes []UnremovedNode

	q1 := `
SELECT inst.name, inst.uuid, inst.subsystem_id, inst.parent_uuid, qgm.latest_data_start_ts
FROM (
	SELECT instance_id, MAX(start_ts) AS latest_data_start_ts
	FROM query_global_metrics
	GROUP BY instance_id
) qgm
JOIN instances inst ON qgm.instance_id = inst.instance_id
WHERE (inst.subsystem_id = ? OR inst.subsystem_id = ? OR inst.subsystem_id = ?)
`
	q2 := `
SELECT name, uuid, subsystem_id, parent_uuid, NULL AS latest_data_start_ts
FROM instances
WHERE (deleted IS NULL OR deleted = ?) AND (instances.subsystem_id = ? OR instances.subsystem_id = ? OR instances.subsystem_id = ?)
`

	q1Args := []interface{}{SubsystemMySQL, SubsystemMongo, SubsystemPostgreSQL}
	q2Args := []interface{}{qanDeletedTimeZero, SubsystemMySQL, SubsystemMongo, SubsystemPostgreSQL}
	if instanceName != "" {
		q1 += " AND inst.name = ?"
		q2 += " AND name = ?"
		q1Args = append(q1Args, instanceName)
		q2Args = append(q2Args, instanceName)
	}

	if checkData {
		q2Args = append(q1Args, q2Args...)
		q2 = fmt.Sprintf(" %s UNION DISTINCT %s", q1, q2)
	}

	q := fmt.Sprintf(`
SELECT inst2.name, inst2.uuid, inst2.subsystem_id, inst1.name AS os_name, inst2.latest_data_start_ts
FROM instances inst1
JOIN (
	%s
) inst2 ON inst1.uuid = inst2.parent_uuid
`, q2)

	rows, err := svc.db.Query(q, q2Args...)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var name, instanceUUID, osName string
	var subsystemID int
	var latestDataStartTs sql.NullTime
	nodeMap := make(map[string]*UnremovedNode)
	for rows.Next() {
		err = rows.Scan(&name, &instanceUUID, &subsystemID, &osName, &latestDataStartTs)
		if err != nil {
			return nil, err
		}
		if n, ok := nodeMap[instanceUUID]; !ok {
			nodeMap[instanceUUID] = &UnremovedNode{
				Name:         name,
				InstanceUUID: instanceUUID,
				SubsystemID:  subsystemID,
				OSName:       osName,
			}
		} else if latestDataStartTs.Valid && latestDataStartTs.Time.After(n.LatestDataStartTs) {
			n.LatestDataStartTs = latestDataStartTs.Time
		}
	}

	for _, node := range nodeMap {
		nodes = append(nodes, *node)
	}
	return nodes, nil
}

// getQANConfig returns qan config from the QAN API.
// Nil will be returned the qan config is not found
func (svc *Service) getQANConfig(ctx context.Context, qanURL *url.URL, uuid string) (*config.RunningQAN, error) {
	url := *qanURL
	url.Path = path.Join(url.Path, "qan", "config", uuid)
	req, err := http.NewRequest("GET", url.String(), nil)

	if err != nil {
		return nil, errors.WithStack(err)
	}

	rb, _ := httputil.DumpRequestOut(req, true)
	logger.Get(ctx).WithField("component", "qan").Debugf("getQANConfig request:\n\n%s\n", rb)

	resp, err := svc.qanAPI.Do(req)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	defer resp.Body.Close()

	rb, _ = httputil.DumpResponse(resp, true)

	if resp.StatusCode == 404 {
		return nil, nil
	}

	if resp.StatusCode != 200 {
		logger.Get(ctx).WithField("component", "qan").Errorf("getQANConfig response:\n\n%s\n", rb)
		return nil, errors.Errorf("unexpected QAN response status code %d", resp.StatusCode)
	}

	logger.Get(ctx).WithField("component", "qan").Debugf("getQANConfig response:\n\n%s\n", rb)

	var config config.RunningQAN
	if err = json.NewDecoder(resp.Body).Decode(&config); err != nil {
		return nil, errors.WithStack(err)
	}

	return &config, nil
}

func (svc *Service) AddToolReport(ctx context.Context, instanceName string, ts time.Time, toolType string, payload []byte) error {
	var instanceID int
	if err := svc.db.QueryRowContext(ctx, "SELECT instance_id FROM instances WHERE name = ?", instanceName).Scan(&instanceID); err != nil {
		return err
	}

	_, err := svc.db.Exec("INSERT INTO tool_reports (instance_id, ts, `type`, payload) VALUES (?, ?, ?, ?)", instanceID, ts, toolType, payload)
	return err
}

type ToolReport struct {
	InstanceName string
	Ts           time.Time
	Type         string
	Payload      string
}

func (svc *Service) GetLatestToolReport(ctx context.Context, instanceName, toolType string) (*ToolReport, error) {
	var toolReport ToolReport
	if err := svc.db.QueryRowContext(
		ctx,
		`SELECT
			i.name,
			tr.ts,
			tr.type,
			tr.payload
		FROM tool_reports tr
		JOIN instances i ON tr.instance_id = i.instance_id
		WHERE i.name = ? AND tr.type = ?
		ORDER BY tr.ts DESC
		LIMIT 1
		`,
		instanceName, toolType,
	).Scan(&toolReport.InstanceName, &toolReport.Ts, &toolReport.Type, &toolReport.Payload); err != nil {
		return nil, err
	}

	return &toolReport, nil
}
