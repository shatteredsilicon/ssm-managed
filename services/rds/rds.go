// pmm-managed
// Copyright (C) 2017 Percona LLC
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

// Package rds contains business logic of working with AWS RDS.
package rds

import (
	"context"
	"database/sql"
	"fmt"
	"io/ioutil"
	"net/http"
	"os/exec"
	"sort"
	"time"

	"github.com/AlekSi/pointer"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/smithy-go"
	"github.com/go-sql-driver/mysql"
	servicelib "github.com/percona/kardianos-service"
	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/reform.v1"

	"github.com/shatteredsilicon/ssm-managed/models"
	"github.com/shatteredsilicon/ssm-managed/services"
	"github.com/shatteredsilicon/ssm-managed/services/agent"
	pgService "github.com/shatteredsilicon/ssm-managed/services/postgresql"
	"github.com/shatteredsilicon/ssm-managed/services/prometheus"
	"github.com/shatteredsilicon/ssm-managed/services/ssm"
	"github.com/shatteredsilicon/ssm-managed/utils"
	"github.com/shatteredsilicon/ssm-managed/utils/logger"
	"github.com/shatteredsilicon/ssm-managed/utils/ports"
	"github.com/shatteredsilicon/ssm/proto/config"
)

const (
	// maximum time for AWS discover APIs calls
	awsDiscoverTimeout = 7 * time.Second

	defaultRegion = "us-east-1"
)

var (
	defaultMySQLQANConfig      = config.QAN{CollectFrom: ssm.RDSSlowlogCollectFrom}
	defaultPostgreSQLQANConfig = config.QAN{CollectFrom: ssm.RDSLogfileCollectForm}
)

type ServiceConfig struct {
	MySQLdExporterPath     string
	PostgreSQLExporterPath string
	RDSExporterPath        string
	RDSExporterConfigPath  string

	Prometheus    *prometheus.Service
	PostgreSQL    *pgService.Service
	Supervisor    services.Supervisor
	DB            *reform.DB
	PortsRegistry *ports.Registry
	SSM           *ssm.Service
	ToolAgent     *agent.ToolAgent

	RDSEnableGovCloud bool
	RDSEnableCnCloud  bool

	SSMServerNodeID int32
}

// Service is responsible for interactions with AWS RDS.
type Service struct {
	*ServiceConfig
	httpClient *http.Client
}

// NewService creates a new service.
func NewService(config *ServiceConfig) (*Service, error) {
	for _, path := range []*string{
		&config.MySQLdExporterPath,
		&config.RDSExporterPath,
	} {
		if *path == "" {
			continue
		}
		p, err := exec.LookPath(*path)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		*path = p
	}

	svc := &Service{
		ServiceConfig: config,
		httpClient:    new(http.Client),
	}
	return svc, nil
}

// InstanceID uniquely identifies RDS instance.
// http://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/Overview.DBInstance.html
// Each DB instance has a DB instance identifier. This customer-supplied name uniquely identifies the DB instance when interacting
// with the Amazon RDS API and AWS CLI commands. The DB instance identifier must be unique for that customer in an AWS Region.
type InstanceID struct {
	Region string
	Name   string // DBInstanceIdentifier
}

type Instance struct {
	Node    models.RDSNode
	Service models.RDSService
	Agent   *models.Agent
}

func (svc *Service) ApplyPrometheusConfiguration(ctx context.Context, q *reform.Querier) error {
	rdsMySQLHR := &prometheus.ScrapeConfig{
		JobName:        "rds-mysql-hr",
		ScrapeInterval: "1s",
		ScrapeTimeout:  "1s",
		MetricsPath:    "/metrics-hr",
		HonorLabels:    true,
		RelabelConfigs: []prometheus.RelabelConfig{{
			TargetLabel: "job",
			Replacement: "mysql",
		}},
		MetricRelabelConfigs: []prometheus.RelabelConfig{
			{
				SourceLabels: []model.LabelName{"__name__"},
				TargetLabel:  "__name__",
				Regex:        "(mysql_global_status_binlog_cache_use|mysql_global_status_binlog_cache_disk_use|mysql_global_status_binlog_stmt_cache_use|mysql_global_status_binlog_stmt_cache_disk_use|mysql_global_status_connections|mysql_global_status_queries|mysql_global_status_questions|mysql_global_status_created_tmp_tables|mysql_global_status_created_tmp_disk_tables|mysql_global_status_created_tmp_files|mysql_global_status_select_full_join|mysql_global_status_select_full_range_join|mysql_global_status_select_range|mysql_global_status_select_range_check|mysql_global_status_select_scan|mysql_global_status_sort_rows|mysql_global_status_sort_range|mysql_global_status_sort_merge_passes|mysql_global_status_sort_scan|mysql_global_status_slow_queries|mysql_global_status_aborted_connects|mysql_global_status_aborted_clients|mysql_global_status_table_locks_immediate|mysql_global_status_table_locks_waited|mysql_global_status_threads_created|mysql_global_status_bytes_received|mysql_global_status_bytes_sent|mysql_global_status_auroradb_commits|mysql_global_status_auroradb_commit_latency|mysql_global_status_auroradb_ddl_stmt_duration|mysql_global_status_auroradb_select_stmt_duration|mysql_global_status_auroradb_insert_stmt_duration|mysql_global_status_auroradb_update_stmt_duration|mysql_global_status_auroradb_delete_stmt_duration|mysql_global_status_qcache_hits|mysql_global_status_qcache_inserts|mysql_global_status_qcache_not_cached|mysql_global_status_qcache_lowmem_prunes|mysql_global_status_opened_files|mysql_global_status_opened_tables|mysql_global_status_table_open_cache_hits|mysql_global_status_table_open_cache_misses|mysql_global_status_opened_table_definitions|mysql_global_status_table_open_cache_overflows|mysql_global_status_auroradb_thread_deadlocks|mysql_global_status_aurora_missing_history_on_replica_incidents|mysql_global_status_aurora_reserved_mem_exceeded_incidents|mysql_global_status_key_reads|mysql_global_status_key_read_requests|mysql_global_status_key_writes|mysql_global_status_aria_pagecache_reads|mysql_global_status_aria_pagecache_writes|mysql_global_status_aria_transaction_log_syncs|mysql_global_status_aria_pagecache_read_requests|mysql_global_status_aria_pagecache_write_requests|mysql_global_status_key_write_requests|mysql_global_status_innodb_max_trx_id|mysql_global_status_innodb_log_writes|mysql_global_status_innodb_os_log_written|mysql_global_status_innodb_onlineddl_rowlog_pct_used|mysql_global_status_innodb_onlineddl_rowlog_rows|mysql_global_status_innodb_defragment_compression_failures|mysql_global_status_innodb_defragment_failures|mysql_global_status_innodb_row_lock_waits|mysql_global_status_innodb_row_lock_time|mysql_global_status_innodb_data_reads|mysql_global_status_innodb_data_writes|mysql_global_status_innodb_data_fsyncs|mysql_global_status_innodb_deadlocks|mysql_global_status_innodb_buffer_pool_read_requests|mysql_global_status_innodb_buffer_pool_write_requests|mysql_global_status_innodb_buffer_pool_reads|mysql_global_status_innodb_pages_created|mysql_global_status_innodb_pages_read|mysql_global_status_innodb_pages_written|mysql_global_status_innodb_buffer_pool_read_ahead|mysql_global_status_innodb_buffer_pool_read_ahead_rnd|mysql_global_status_innodb_buffer_pool_read_ahead_evicted|mysql_global_status_innodb_ibuf_merges|mysql_global_status_innodb_ibuf_merged_inserts|mysql_global_status_innodb_ibuf_merged_deletes|mysql_global_status_innodb_ibuf_merged_delete_marks|mysql_global_status_rocksdb_block_cache_hit|mysql_global_status_rocksdb_block_cache_miss|mysql_global_status_rocksdb_block_cache_add|mysql_global_status_rocksdb_block_cache_add_failures|mysql_global_status_rocksdb_block_cache_bytes_read|mysql_global_status_rocksdb_block_cache_bytes_write|mysql_global_status_rocksdb_block_cache_index_hit|mysql_global_status_rocksdb_block_cache_index_miss|mysql_global_status_rocksdb_block_cache_index_add|mysql_global_status_rocksdb_block_cache_index_bytes_insert|mysql_global_status_rocksdb_block_cache_index_bytes_evict|mysql_global_status_rocksdb_block_cache_filter_hit|mysql_global_status_rocksdb_block_cache_filter_miss|mysql_global_status_rocksdb_block_cache_filter_add|mysql_global_status_rocksdb_block_cache_filter_bytes_insert|mysql_global_status_rocksdb_block_cache_filter_bytes_evict|mysql_global_status_rocksdb_block_cache_data_bytes_insert|mysql_global_status_rocksdb_bloom_filter_useful|mysql_global_status_rocksdb_memtable_hit|mysql_global_status_rocksdb_memtable_miss|mysql_global_status_rocksdb_number_keys_read|mysql_global_status_rocksdb_number_keys_written|mysql_global_status_rocksdb_number_keys_updated|mysql_global_status_rocksdb_get_hit_l0|mysql_global_status_rocksdb_get_hit_l1|mysql_global_status_rocksdb_number_db_seek|mysql_global_status_rocksdb_number_db_seek_found|mysql_global_status_rocksdb_number_db_next|mysql_global_status_rocksdb_number_db_next_found|mysql_global_status_rocksdb_number_db_prev|mysql_global_status_rocksdb_number_db_prev_found|mysql_global_status_rocksdb_bytes_read|mysql_global_status_rocksdb_bytes_written|mysql_global_status_rocksdb_iter_bytes_read|mysql_global_status_rocksdb_write_self|mysql_global_status_rocksdb_write_other|mysql_global_status_rocksdb_write_timeout|mysql_global_status_rocksdb_write_wal|mysql_global_status_rocksdb_wal_synced|mysql_global_status_rocksdb_wal_bytes|mysql_global_status_rocksdb_number_reseeks_iteration|mysql_global_status_rocksdb_rows_inserted|mysql_global_status_rocksdb_rows_updated|mysql_global_status_rocksdb_rows_deleted|mysql_global_status_rocksdb_rows_read|mysql_global_status_rocksdb_rows_expired|mysql_global_status_rocksdb_system_rows_deleted|mysql_global_status_rocksdb_system_rows_inserted|mysql_global_status_rocksdb_system_rows_read|mysql_global_status_rocksdb_system_rows_updated|mysql_global_status_rocksdb_no_file_opens|mysql_global_status_rocksdb_no_file_closes|mysql_global_status_rocksdb_no_file_errors|mysql_global_status_rocksdb_stall_l0_file_count_limit_slowdowns|mysql_global_status_rocksdb_stall_l0_file_count_limit_stops|mysql_global_status_rocksdb_stall_locked_l0_file_count_limit_slowdowns|mysql_global_status_rocksdb_stall_locked_l0_file_count_limit_stops|mysql_global_status_rocksdb_stall_memtable_limit_slowdowns|mysql_global_status_rocksdb_stall_memtable_limit_stops|mysql_global_status_tokudb_txn_begin|mysql_global_status_tokudb_txn_begin_read_only|mysql_global_status_tokudb_txn_commits|mysql_global_status_tokudb_txn_aborts|mysql_global_status_tokudb_messages_injected_at_root|mysql_global_status_tokudb_broadcase_messages_injected_at_root|mysql_global_status_tokudb_messages_injected_at_root_bytes|mysql_global_status_tokudb_messages_flushed_from_h1_to_leaves_bytes|mysql_global_status_tokudb_leaf_compression_to_memory_seconds|mysql_global_status_tokudb_leaf_decompression_to_memory_seconds|mysql_global_status_tokudb_leaf_serialization_to_memory_seconds|mysql_global_status_tokudb_leaf_deserialization_to_memory_seconds|mysql_global_status_tokudb_nonleaf_compression_to_memory_seconds|mysql_global_status_tokudb_nonleaf_decompression_to_memory_seconds|mysql_global_status_tokudb_nonleaf_serialization_to_memory_seconds|mysql_global_status_tokudb_nonleaf_deserialization_to_memory_seconds|mysql_global_status_tokudb_promotion_injections_at_depth_0|mysql_global_status_tokudb_promotion_injections_at_depth_1|mysql_global_status_tokudb_promotion_injections_at_depth_2|mysql_global_status_tokudb_promotion_injections_at_depth_3|mysql_global_status_tokudb_promotion_injections_lower_than_depth_3|mysql_global_status_tokudb_promotion_stopped_nonempty_buffer|mysql_global_status_tokudb_promotion_stopped_at_height_1|mysql_global_status_tokudb_promotion_stopped_child_locked_or_not_in_memory|mysql_global_status_tokudb_promotion_stopped_child_not_fully_in_memory|mysql_global_status_tokudb_promotion_stopped_after_locking_child|mysql_global_status_tokudb_leaf_nodes_created|mysql_global_status_tokudb_nonleaf_nodes_created|mysql_global_status_tokudb_leaf_nodes_destroyed|mysql_global_status_tokudb_nonleaf_nodes_destroyed|mysql_global_status_tokudb_messages_ignored_by_leaf_due_to_msn|mysql_global_status_tokudb_cursor_skip_deleted_leaf_entry|mysql_global_status_tokudb_leaf_entry_apply_gc_bytes_out|mysql_global_status_tokudb_leaf_entry_apply_gc_bytes_in|mysql_global_status_tokudb_cachetable_evictions|mysql_global_status_tokudb_cachetable_miss|mysql_global_status_tokudb_cachetable_miss_time|mysql_global_status_tokudb_cachetable_prefetches|mysql_global_status_tokudb_leaf_node_partial_evictions|mysql_global_status_tokudb_nonleaf_node_partial_evictions|mysql_global_status_tokudb_leaf_node_partial_evictions_bytes|mysql_global_status_tokudb_nonleaf_node_partial_evictions_bytes|mysql_global_status_tokudb_leaf_node_full_evictions|mysql_global_status_tokudb_nonleaf_node_full_evictions|mysql_global_status_tokudb_leaf_node_full_evictions_bytes|mysql_global_status_tokudb_nonleaf_node_full_evictions_bytes|mysql_global_status_tokudb_checkpoint_taken|mysql_global_status_tokudb_checkpoint_duration|mysql_global_status_tokudb_checkpoint_begin_time|mysql_global_status_tokudb_checkpoint_end_time|mysql_global_status_tokudb_leaf_nodes_flushed_checkpoint_seconds|mysql_global_status_tokudb_nonleaf_nodes_flushed_to_disk_checkpoint_seconds|mysql_global_status_tokudb_leaf_nodes_flushed_not_checkpoint_seconds|mysql_global_status_tokudb_nonleaf_nodes_flushed_to_disk_not_checkpoint_seconds|mysql_global_status_tokudb_leaf_nodes_flushed_checkpoint_bytes|mysql_global_status_tokudb_nonleaf_nodes_flushed_to_disk_checkpoint_bytes|mysql_global_status_tokudb_leaf_nodes_flushed_checkpoint_uncompressed_bytes|mysql_global_status_tokudb_nonleaf_nodes_flushed_to_disk_checkpoint_uncompressed_by|mysql_global_status_tokudb_leaf_nodes_flushed_not_checkpoint_bytes|mysql_global_status_tokudb_nonleaf_nodes_flushed_to_disk_not_checkpoint_bytes|mysql_global_status_tokudb_pivots_fetched_for_query_bytes|mysql_global_status_tokudb_pivots_fetched_for_prefetch_bytes|mysql_global_status_tokudb_pivots_fetched_for_write_bytes|mysql_global_status_tokudb_pivots_fetched_for_query_seconds|mysql_global_status_tokudb_pivots_fetched_for_prefetch_seconds|mysql_global_status_tokudb_pivots_fetched_for_write_seconds|mysql_global_status_tokudb_basements_fetched_target_query_bytes|mysql_global_status_tokudb_basements_fetched_prefetch_bytes|mysql_global_status_tokudb_basements_fetched_for_write_bytes|mysql_global_status_tokudb_basements_fetched_prelocked_range_bytes|mysql_global_status_tokudb_basements_fetched_target_query_seconds|mysql_global_status_tokudb_basements_fetched_prefetch_seconds|mysql_global_status_tokudb_basements_fetched_for_write_seconds|mysql_global_status_tokudb_basements_fetched_prelocked_range_seconds|mysql_global_status_tokudb_buffers_fetched_target_query_bytes|mysql_global_status_tokudb_buffers_fetched_prefetch_bytes|mysql_global_status_tokudb_buffers_fetched_for_write_bytes|mysql_global_status_tokudb_buffers_fetched_prelocked_range_bytes|mysql_global_status_tokudb_buffers_fetched_target_query_seconds|mysql_global_status_tokudb_buffers_fetched_prefetch_seconds|mysql_global_status_tokudb_buffers_fetched_for_write_seconds|mysql_global_status_tokudb_buffers_fetched_prelocked_range_seconds|mysql_global_status_tokudb_logger_writes|mysql_global_status_tokudb_logger_writes_bytes|mysql_global_status_tokudb_filesystem_fsync_num|mysql_global_status_tokudb_logger_writes_seconds|mysql_global_status_tokudb_filesystem_fsync_time|mysql_global_status_tokudb_locktree_wait_time|mysql_global_status_tokudb_cachetable_cleaner_executions|mysql_global_status_tokudb_cachetable_pool_client_total_items_processed|mysql_global_status_tokudb_cachetable_pool_cachetable_total_items_processed|mysql_global_status_tokudb_cachetable_pool_checkpoint_total_items_processed|mysql_global_status_wsrep_flow_control_paused_ns|mysql_global_status_wsrep_local_cert_failures|mysql_global_status_wsrep_local_bf_aborts|mysql_global_status_wsrep_flow_control_sent|mysql_global_status_wsrep_received_bytes|mysql_global_status_wsrep_replicated_bytes|mysql_global_status_wsrep_received|mysql_global_status_wsrep_replicated|mysql_global_status_wsrep_flow_control_recv)",
				Replacement:  "${1}_total",
			},
		},
	}
	rdsMySQLMR := &prometheus.ScrapeConfig{
		JobName:        "rds-mysql-mr",
		ScrapeInterval: "5s",
		ScrapeTimeout:  "1s",
		MetricsPath:    "/metrics-mr",
		HonorLabels:    true,
		RelabelConfigs: []prometheus.RelabelConfig{{
			TargetLabel: "job",
			Replacement: "mysql",
		}},
		MetricRelabelConfigs: []prometheus.RelabelConfig{
			{
				SourceLabels: []model.LabelName{"__name__"},
				TargetLabel:  "__name__",
				Regex:        "(mysql_slave_status_relay_log_space)",
				Replacement:  "${1}_total",
			},
		},
	}
	rdsMySQLLR := &prometheus.ScrapeConfig{
		JobName:        "rds-mysql-lr",
		ScrapeInterval: "60s",
		ScrapeTimeout:  "5s",
		MetricsPath:    "/metrics-lr",
		HonorLabels:    true,
		RelabelConfigs: []prometheus.RelabelConfig{{
			TargetLabel: "job",
			Replacement: "mysql",
		}},
		MetricRelabelConfigs: []prometheus.RelabelConfig{
			{
				SourceLabels: []model.LabelName{"__name__"},
				TargetLabel:  "__name__",
				Regex:        "(mysql_info_schema_user_statistics_total_connections|mysql_global_variables_binlog_cache_size|mysql_global_variables_binlog_stmt_cache_size)",
				Replacement:  "${1}_count",
			},
		},
	}
	rdsBasic := &prometheus.ScrapeConfig{
		JobName:        "rds-basic",
		ScrapeInterval: "60s",
		ScrapeTimeout:  "55s",
		MetricsPath:    "/basic",
		HonorLabels:    true,
	}
	rdsEnhanced := &prometheus.ScrapeConfig{
		JobName:        "rds-enhanced",
		ScrapeInterval: "10s",
		ScrapeTimeout:  "9s",
		MetricsPath:    "/enhanced",
		HonorLabels:    true,
	}
	rdsPostgreSQL := &prometheus.ScrapeConfig{
		JobName:        "rds-postgresql",
		ScrapeInterval: "1s",
		ScrapeTimeout:  "1s",
		MetricsPath:    "/metrics",
		RelabelConfigs: []prometheus.RelabelConfig{{
			TargetLabel: "job",
			Replacement: "postgresql",
		}},
		MetricRelabelConfigs: []prometheus.RelabelConfig{
			{
				SourceLabels: []model.LabelName{"__name__"},
				TargetLabel:  "__name__",
				Regex:        "(pg_stat_database_xact_commit|pg_stat_database_xact_rollback|pg_stat_database_temp_bytes|pg_stat_database_deadlocks|pg_stat_database_conflicts|pg_stat_database_blk_read_time|pg_stat_database_blk_write_time|pg_stat_bgwriter_buffers_alloc|pg_stat_bgwriter_checkpoint_write_time|pg_stat_bgwriter_checkpoint_sync_time|pg_stat_database_conflicts_confl_tablespace|pg_stat_database_conflicts_confl_snapshot|pg_stat_database_conflicts_confl_lock|pg_stat_database_conflicts_confl_deadlock|pg_stat_database_conflicts_confl_bufferpin|pg_stat_bgwriter_buffers_checkpoint|pg_stat_bgwriter_buffers_clean|pg_stat_bgwriter_buffers_backend|pg_stat_bgwriter_buffers_backend_fsync|pg_stat_database_tup_fetched|pg_stat_database_tup_returned|pg_stat_database_tup_inserted|pg_stat_database_tup_updated|pg_stat_database_tup_deleted)",
				Replacement:  "${1}_total",
			},
		},
	}

	awsRegionLabelValues, err := svc.Prometheus.GetLabelValues("aws_region")
	if err != nil {
		return errors.WithStack(err)
	}

	nodes, err := q.FindAllFrom(models.RDSNodeTable, "type", models.RDSNodeType)
	if err != nil {
		return errors.WithStack(err)
	}
	for _, n := range nodes {
		node := n.(*models.RDSNode)

		var service models.RDSService
		if e := q.SelectOneTo(&service, "WHERE node_id = ? AND type = ?", node.ID, models.RDSServiceType); e == sql.ErrNoRows {
			continue
		} else if e != nil {
			return errors.WithStack(e)
		}

		// FIXME PMM 2.0: Remove labels from Prometheus configuration, fix sorting.
		// https://jira.percona.com/browse/PMM-3162

		agents, err := models.AgentsForServiceID(q, service.ID)
		if err != nil {
			return err
		}
		for _, agent := range agents {
			commonLabels := []prometheus.LabelPair{
				{Name: "instance", Value: node.Name},
			}
			if len(awsRegionLabelValues.Data) > 0 {
				commonLabels = append(commonLabels, prometheus.LabelPair{
					Name: "aws_region", Value: node.Region,
				})
			}

			switch agent.Type {
			case models.MySQLdExporterAgentType:
				a := models.MySQLdExporter{ID: agent.ID}
				if e := q.Reload(&a); e != nil {
					return errors.WithStack(e)
				}
				logger.Get(ctx).WithField("component", "rds").Infof("%s %s %s %d", a.Type, node.Name, node.Region, *a.ListenPort)

				sc := prometheus.StaticConfig{
					Targets: []string{fmt.Sprintf("127.0.0.1:%d", *a.ListenPort)},
					Labels:  commonLabels,
				}
				rdsMySQLHR.StaticConfigs = append(rdsMySQLHR.StaticConfigs, sc)
				rdsMySQLMR.StaticConfigs = append(rdsMySQLMR.StaticConfigs, sc)
				rdsMySQLLR.StaticConfigs = append(rdsMySQLLR.StaticConfigs, sc)

			case models.PostgresExporterAgentType:
				a := models.PostgresExporter{ID: agent.ID}
				if e := q.Reload(&a); e != nil {
					return errors.WithStack(e)
				}
				logger.Get(ctx).WithField("component", "rds").Infof("%s %s %s %d", a.Type, node.Name, node.Region, *a.ListenPort)

				sc := prometheus.StaticConfig{
					Targets: []string{fmt.Sprintf("127.0.0.1:%d", *a.ListenPort)},
					Labels:  commonLabels,
				}
				rdsPostgreSQL.StaticConfigs = append(rdsPostgreSQL.StaticConfigs, sc)

			case models.RDSExporterAgentType:
				a := models.RDSExporter{ID: agent.ID}
				if e := q.Reload(&a); e != nil {
					return errors.WithStack(e)
				}
				logger.Get(ctx).WithField("component", "rds").Infof("%s %s %s %d", a.Type, node.Name, node.Region, *a.ListenPort)

				sc := prometheus.StaticConfig{
					Targets: []string{fmt.Sprintf("127.0.0.1:%d", *a.ListenPort)},
					Labels:  commonLabels,
				}
				rdsBasic.StaticConfigs = append(rdsBasic.StaticConfigs, sc)
				rdsEnhanced.StaticConfigs = append(rdsEnhanced.StaticConfigs, sc)
			}
		}
	}

	// sort by region and name
	sorterFor := func(sc []prometheus.StaticConfig) func(int, int) bool {
		return func(i, j int) bool {
			if sc[i].Labels[0].Value != sc[j].Labels[0].Value {
				return sc[i].Labels[0].Value < sc[j].Labels[0].Value
			}
			return sc[i].Labels[1].Value < sc[j].Labels[1].Value
		}
	}
	sort.Slice(rdsMySQLHR.StaticConfigs, sorterFor(rdsMySQLHR.StaticConfigs))
	sort.Slice(rdsMySQLMR.StaticConfigs, sorterFor(rdsMySQLMR.StaticConfigs))
	sort.Slice(rdsMySQLLR.StaticConfigs, sorterFor(rdsMySQLLR.StaticConfigs))
	sort.Slice(rdsBasic.StaticConfigs, sorterFor(rdsBasic.StaticConfigs))
	sort.Slice(rdsEnhanced.StaticConfigs, sorterFor(rdsEnhanced.StaticConfigs))
	sort.Slice(rdsPostgreSQL.StaticConfigs, sorterFor(rdsPostgreSQL.StaticConfigs))

	return svc.Prometheus.SetScrapeConfigs(ctx, false, rdsMySQLHR, rdsMySQLMR, rdsMySQLLR, rdsBasic, rdsEnhanced, rdsPostgreSQL)
}

func (svc *Service) Discover(ctx context.Context, accessKey, secretKey string) ([]Instance, error) {
	l := logger.Get(ctx).WithField("component", "rds")

	// do not break our API if some AWS region is slow or down
	ctx, cancel := context.WithTimeout(ctx, awsDiscoverTimeout)
	defer cancel()
	var g errgroup.Group
	instances := make(chan Instance)

	accountOpts := [](func(*awsConfig.LoadOptions) error){awsConfig.WithRegion(defaultRegion)}
	regionOpts := [](func(*awsConfig.LoadOptions) error){
		awsConfig.WithHTTPClient(svc.httpClient),
		awsConfig.WithLogger(awsLogger{loggerFunc: l.Debug}),
	}
	if accessKey != "" || secretKey != "" {
		accountOpts = append(accountOpts, awsConfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")))
		regionOpts = append(regionOpts, awsConfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")))
	}

	cfg, err := awsConfig.LoadDefaultConfig(ctx, accountOpts...)
	if err != nil {
		return nil, err
	}

	regions, err := ec2.NewFromConfig(cfg).DescribeRegions(ctx, &ec2.DescribeRegionsInput{
		AllRegions: aws.Bool(true),
	})
	if err != nil {
		return nil, err
	}

	for _, r := range regions.Regions {
		region := *r.RegionName
		g.Go(func() error {
			cfg, err := awsConfig.LoadDefaultConfig(ctx,
				append(
					[](func(*awsConfig.LoadOptions) error){awsConfig.WithRegion(region)},
					regionOpts...,
				)...,
			)
			if err != nil {
				return errors.WithStack(err)
			}

			out, err := rds.NewFromConfig(cfg).DescribeDBInstances(ctx, new(rds.DescribeDBInstancesInput))
			if err != nil {
				l.WithField("region", region).Error(err)

				var ae smithy.APIError
				if errors.As(err, &ae) {
					switch ae.ErrorCode() {
					case "InvalidClientTokenId", "EmptyStaticCreds":
						return status.Error(codes.InvalidArgument, ae.ErrorMessage())
					default:
						return err
					}
				}

				return errors.WithStack(err)
			}

			l.Debugf("Got %d instances from %s.", len(out.DBInstances), region)
			for _, db := range out.DBInstances {
				instances <- Instance{
					Node: models.RDSNode{
						Type: models.RDSNodeType,
						Name: *db.DBInstanceIdentifier,

						Region: region,
					},
					Service: models.RDSService{
						Type: models.RDSServiceType,

						Address:       db.Endpoint.Address,
						Port:          pointer.ToUint16(uint16(*db.Endpoint.Port)),
						Engine:        db.Engine,
						EngineVersion: db.EngineVersion,
					},
				}
			}
			return nil
		})
	}

	go func() {
		g.Wait()
		close(instances)
	}()

	// sort by region and name
	var res []Instance
	for i := range instances {
		res = append(res, i)
	}
	sort.Slice(res, func(i, j int) bool {
		if res[i].Node.Region != res[j].Node.Region {
			return res[i].Node.Region < res[j].Node.Region
		}
		return res[i].Node.Name < res[j].Node.Name
	})
	return res, g.Wait()
}

func (svc *Service) List(ctx context.Context) ([]Instance, error) {
	var res []Instance
	err := svc.DB.InTransaction(func(tx *reform.TX) error {
		structs, e := tx.SelectAllFrom(models.RDSNodeTable, "WHERE type = ? ORDER BY id", models.RDSNodeType)
		if e != nil {
			return e
		}
		nodes := make([]models.RDSNode, len(structs))
		for i, str := range structs {
			nodes[i] = *str.(*models.RDSNode)
		}

		structs, e = tx.SelectAllFrom(models.RDSServiceTable, "WHERE type = ? ORDER BY id", models.RDSServiceType)
		if e != nil {
			return e
		}
		services := make([]models.RDSService, len(structs))
		for i, str := range structs {
			services[i] = *str.(*models.RDSService)
		}

		structs, e = tx.SelectAllFrom(models.AgentServiceView, "")
		serviceAgents := make(map[int32]int32)
		for _, str := range structs {
			agentService := *str.(*models.AgentService)
			serviceAgents[agentService.ServiceID] = agentService.AgentID
		}

		structs, e = tx.SelectAllFrom(models.AgentTable, "")
		agents := make(map[int32]models.Agent)
		for _, str := range structs {
			a := *str.(*models.Agent)
			agents[a.ID] = a
		}

		for _, node := range nodes {
			for _, service := range services {
				if node.ID == service.NodeID {
					in := Instance{
						Node:    node,
						Service: service,
					}
					if sa, ok := serviceAgents[service.ID]; ok {
						if a, ok := agents[sa]; ok {
							in.Agent = &a
						}
					}

					res = append(res, in)
				}
			}
		}
		return nil
	})
	return res, err
}

// GetDBService retrieve a rds service record with qan_db_instance_id
func (svc *Service) GetDBService(ctx context.Context, uuid string) (*models.RDSServiceDetail, error) {
	var s models.RDSServiceDetail
	err := svc.DB.QueryRow(fmt.Sprintf(`
		SELECT s.id, s.type, s.node_id, s.aws_access_key, s.aws_secret_key,
			s.address, s.port, s.engine, s.engine_version, n.region, n.name AS instance
		FROM %s a
		JOIN %s ags ON a.id = ags.agent_id
		JOIN %s s ON ags.service_id = s.id
		JOIN %s n ON s.node_id = n.id
		WHERE a.qan_db_instance_uuid = ?
	`, models.AgentTable.Name(), models.AgentServiceView.Name(), models.ServiceTable.Name(), models.NodeTable.Name()), uuid).Scan(
		&s.ID, &s.Type, &s.NodeID, &s.AWSAccessKey, &s.AWSSecretKey,
		&s.Address, &s.Port, &s.Engine, &s.EngineVersion, &s.Region, &s.Instance,
	)
	return &s, err
}

func (svc *Service) addMySQLdExporter(ctx context.Context, tx *reform.TX, service *models.RDSService, username, password string) error {
	// insert mysqld_exporter agent and association
	port, err := svc.PortsRegistry.Reserve()
	if err != nil {
		return err
	}
	agent := &models.MySQLdExporter{
		Type:         models.MySQLdExporterAgentType,
		RunsOnNodeID: svc.SSMServerNodeID,

		ServiceUsername: &username,
		ServicePassword: &password,
		ListenPort:      &port,
	}
	if err = tx.Insert(agent); err != nil {
		return errors.WithStack(err)
	}
	if err = tx.Insert(&models.AgentService{AgentID: agent.ID, ServiceID: service.ID}); err != nil {
		return errors.WithStack(err)
	}

	// check connection and a number of tables
	var tableCount int
	dsn := models.MySQLDSN(*service.Address, *service.Port, *agent.ServiceUsername, *agent.ServicePassword)
	db, err := sql.Open("mysql", dsn)
	if err == nil {
		sqlCtx, cancel := context.WithTimeout(ctx, services.SQLCheckTimeout())
		err = db.QueryRowContext(sqlCtx, "SELECT COUNT(*) FROM information_schema.tables").Scan(&tableCount)
		cancel()
		db.Close()
		agent.MySQLDisableTablestats = pointer.ToBool(tableCount > int(services.DisableTablestatsLimit()))
	}
	if err != nil {
		if err, ok := err.(*mysql.MySQLError); ok {
			switch err.Number {
			case 0x414: // 1044
				return status.Error(codes.PermissionDenied, err.Message)
			case 0x415: // 1045
				return status.Error(codes.Unauthenticated, err.Message)
			}
		}
		return errors.WithStack(err)
	}

	// start mysqld_exporter agent
	if svc.MySQLdExporterPath != "" {
		cfg := svc.mysqlExporterCfg(agent, dsn)
		if err = svc.Supervisor.Start(ctx, cfg); err != nil {
			return err
		}
	}

	return nil
}

func (svc *Service) mysqlExporterCfg(agent *models.MySQLdExporter, dsn string) *servicelib.Config {
	name := models.NameForSupervisor(agent.Type, *agent.ListenPort)

	tableStatsValue := "1"
	if agent.MySQLDisableTablestats != nil && *agent.MySQLDisableTablestats {
		// disable tablestats and a few related collectors just like ssm-admin
		tableStatsValue = "0"
	}
	arguments := []string{
		"-collect.binlog_size",
		"-collect.global_status",
		"-collect.global_variables",
		"-collect.info_schema.innodb_metrics",
		"-collect.info_schema.processlist",
		"-collect.info_schema.query_response_time",
		"-collect.info_schema.userstats",
		"-collect.perf_schema.file_events",
		"-collect.slave_status",
		fmt.Sprintf("-collect.auto_increment.columns=%s", tableStatsValue),
		fmt.Sprintf("-collect.info_schema.tables=%s", tableStatsValue),
		fmt.Sprintf("-collect.info_schema.tablestats=%s", tableStatsValue),
		fmt.Sprintf("-collect.perf_schema.indexiowaits=%s", tableStatsValue),
		fmt.Sprintf("-collect.perf_schema.tableiowaits=%s", tableStatsValue),
		fmt.Sprintf("-collect.perf_schema.tablelocks=%s", tableStatsValue),
		fmt.Sprintf("-collect.perf_schema.eventswaits=%s", tableStatsValue),
		fmt.Sprintf("-web.listen-address=127.0.0.1:%d", *agent.ListenPort),
		"-web.auth-file=\"\"",
	}
	sort.Strings(arguments)

	return &servicelib.Config{
		Name:        name,
		DisplayName: name,
		Description: name,
		Executable:  svc.MySQLdExporterPath,
		Arguments:   arguments,
		Environment: []string{fmt.Sprintf("DATA_SOURCE_NAME=%s", dsn)},
	}
}

func (svc *Service) UpdateRDSExporterConfig(tx *reform.TX, excludeNodes ...string) (*rdsExporterConfig, error) {
	// collect all RDS nodes
	var config rdsExporterConfig
	nodes, err := tx.FindAllFrom(models.RDSNodeTable, "type", models.RDSNodeType)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	for _, n := range nodes {
		node := n.(*models.RDSNode)

		if excludeNodes != nil && utils.SliceContains(excludeNodes, node.Name) {
			continue
		}

		var service models.RDSService
		if err = tx.FindOneTo(&service, "node_id", node.ID); err != nil {
			return nil, errors.WithStack(err)
		}

		instance := rdsExporterInstance{
			Region:       node.Region,
			Instance:     node.Name,
			Type:         unknown,
			AWSAccessKey: service.AWSAccessKey,
			AWSSecretKey: service.AWSSecretKey,
		}
		config.Instances = append(config.Instances, instance)
	}
	sort.Slice(config.Instances, func(i, j int) bool {
		if config.Instances[i].Region != config.Instances[j].Region {
			return config.Instances[i].Region < config.Instances[j].Region
		}
		return config.Instances[i].Instance < config.Instances[j].Instance
	})

	// update rds_exporter configuration
	b, err := config.Marshal()
	if err != nil {
		return nil, err
	}
	if err = ioutil.WriteFile(svc.RDSExporterConfigPath, b, 0666); err != nil {
		return nil, errors.WithStack(err)
	}

	return &config, nil
}

func (svc *Service) RDSExporterServiceConfig(agent *models.RDSExporter) *servicelib.Config {
	name := models.NameForSupervisor(agent.Type, *agent.ListenPort)

	return &servicelib.Config{
		Name:        name,
		DisplayName: name,
		Description: name,
		Executable:  svc.RDSExporterPath,
		Arguments: []string{
			fmt.Sprintf("--config.file=%s", svc.RDSExporterConfigPath),
			fmt.Sprintf("--web.listen-address=127.0.0.1:%d", *agent.ListenPort),
		},
	}
}

func (svc *Service) addRDSExporter(ctx context.Context, tx *reform.TX, service *models.RDSService, node *models.RDSNode) error {
	// insert rds_exporter agent and associations
	agent := &models.RDSExporter{
		Type:         models.RDSExporterAgentType,
		RunsOnNodeID: svc.SSMServerNodeID,

		ListenPort: pointer.ToUint16(models.RDSExporterPort),
	}
	var err error
	if err = tx.Insert(agent); err != nil {
		return errors.WithStack(err)
	}
	if err = tx.Insert(&models.AgentService{AgentID: agent.ID, ServiceID: service.ID}); err != nil {
		return errors.WithStack(err)
	}
	if err = tx.Insert(&models.AgentNode{AgentID: agent.ID, NodeID: node.ID}); err != nil {
		return errors.WithStack(err)
	}

	if svc.RDSExporterPath != "" {
		// update rds_exporter configuration
		if _, err = svc.UpdateRDSExporterConfig(tx); err != nil {
			return err
		}

		// restart rds_exporter
		name := models.NameForSupervisor(agent.Type, *agent.ListenPort)
		if err = svc.Supervisor.Stop(ctx, name); err != nil {
			logger.Get(ctx).WithField("component", "rds").Warn(err)
		}
		if err = svc.Supervisor.Start(ctx, svc.RDSExporterServiceConfig(agent)); err != nil {
			return err
		}
	}

	return nil
}

func (svc *Service) addQanAgent(ctx context.Context, tx *reform.TX, service *models.RDSService, node *models.RDSNode, username, password string) error {
	// Despite running a single qan-agent process on PMM Server, we use one database record per MySQL instance
	// to store username/password and UUID.

	// insert qan-agent agent and association
	agent := &models.QanAgent{
		Type:         models.QanAgentAgentType,
		RunsOnNodeID: svc.SSMServerNodeID,

		ServiceUsername: &username,
		ServicePassword: &password,
		ListenPort:      pointer.ToUint16(models.QanAgentPort),
	}
	var err error
	if err = tx.Insert(agent); err != nil {
		return errors.WithStack(err)
	}
	if err = tx.Insert(&models.AgentService{AgentID: agent.ID, ServiceID: service.ID}); err != nil {
		return errors.WithStack(err)
	}

	if svc.SSM == nil {
		return nil
	}

	// DSNs for mysqld_exporter and qan-agent are currently identical,
	// so we do not check connection again

	// start or reconfigure qan-agent
	if service.IsPg() {
		s := svc.PostgreSQLServiceFromRDSService(service)
		if err = svc.SSM.AddQAN(ctx, node.Name, "postgresql", agent.PostgreSQLDSN(s), *service.EngineVersion, agent, defaultPostgreSQLQANConfig, false); err != nil {
			return err
		}
	} else {
		s := svc.MySQLServiceFromRDSService(service)
		if err = svc.SSM.AddQAN(ctx, node.Name, "mysql", models.MySQLDSN(*s.Address, *s.Port, *agent.ServiceUsername, *agent.ServicePassword), *service.EngineVersion, agent, defaultMySQLQANConfig, false); err != nil {
			return err
		}
	}

	// re-save agent with set QANDBInstanceUUID
	if err = tx.Save(agent); err != nil {
		return errors.WithStack(err)
	}

	return nil
}

func (svc *Service) addToolAgent(
	ctx context.Context,
	tx *reform.TX,
	instance string,
	service *models.RDSService,
	username, password string,
	ssl bool,
) error {
	mysqlArgs := fmt.Sprintf("--user %s --password %s --host %s --port %d", username, password, *service.Address, *service.Port)

	pmsCmd := fmt.Sprintf("pt-mysql-summary %s", mysqlArgs)
	pdkcCmd := fmt.Sprintf("pt-duplicate-key-checker %s", mysqlArgs)
	sukcCmd := fmt.Sprintf("st-unused-key-checker %s", mysqlArgs)
	if ssl {
		pmsCmd += " -- --ssl"
		pdkcCmd += " s=true"
		sukcCmd += " s=true"
	}

	return svc.ToolAgent.Add(
		ctx,
		tx,
		&models.Service{
			ID:     service.ID,
			Type:   service.Type,
			NodeID: service.NodeID,
		},
		instance,
		[]agent.ToolAgentConfItem{
			{
				Name:       "pt-mysql-summary",
				Executable: pmsCmd,
			},
			{
				Name:       "pt-duplicate-key-checker",
				Executable: pdkcCmd,
			},
			{
				Name:       "st-unused-key-checker",
				Executable: sukcCmd,
			},
		},
	)
}

func (svc *Service) MySQLServiceFromRDSService(service *models.RDSService) *models.MySQLService {
	return &models.MySQLService{
		ID:     service.ID,
		Type:   service.Type,
		NodeID: service.NodeID,

		Address:       service.Address,
		Port:          service.Port,
		Engine:        service.Engine,
		EngineVersion: service.EngineVersion,
	}
}

func (svc *Service) PostgreSQLServiceFromRDSService(service *models.RDSService) *models.PostgreSQLService {
	return &models.PostgreSQLService{
		ID:     service.ID,
		Type:   service.Type,
		NodeID: service.NodeID,

		Address:       service.Address,
		Port:          service.Port,
		Engine:        service.Engine,
		EngineVersion: service.EngineVersion,
	}
}

func (svc *Service) Add(ctx context.Context, accessKey, secretKey string, id *InstanceID, username, password string) error {
	l := logger.Get(ctx).WithField("component", "rds-add")

	if id.Name == "" {
		return status.Error(codes.InvalidArgument, "RDS instance name is not given.")
	}
	if id.Region == "" {
		return status.Error(codes.InvalidArgument, "RDS instance region is not given.")
	}
	if username == "" {
		return status.Error(codes.InvalidArgument, "Username is not given.")
	}

	instances, err := svc.Discover(ctx, accessKey, secretKey)
	if err != nil {
		l.Error(err)

		// ignore error if there are some results
		if len(instances) == 0 {
			return err
		}
	}

	var add *Instance
	for _, instance := range instances {
		if instance.Node.Name == id.Name && instance.Node.Region == id.Region {
			add = &instance
			break
		}
	}
	if add == nil {
		return status.Errorf(codes.NotFound, "RDS instance %q not found in region %q.", id.Name, id.Region)
	}

	return svc.DB.InTransaction(func(tx *reform.TX) error {
		// insert node
		node := &models.RDSNode{
			Type: models.RDSNodeType,
			Name: add.Node.Name,

			Region: add.Node.Region,
		}
		if err = tx.Insert(node); err != nil {
			if err, ok := err.(*mysql.MySQLError); ok && err.Number == 0x426 {
				return status.Errorf(codes.AlreadyExists, "RDS instance %q already exists in region %q.",
					node.Name, node.Region)
			}
			return errors.WithStack(err)
		}

		// insert service
		service := &models.RDSService{
			Type:   models.RDSServiceType,
			NodeID: node.ID,

			Address:       add.Service.Address,
			Port:          add.Service.Port,
			Engine:        add.Service.Engine,
			EngineVersion: add.Service.EngineVersion,
		}
		if accessKey != "" || secretKey != "" {
			service.AWSAccessKey = &accessKey
			service.AWSSecretKey = &secretKey
		}
		if err = tx.Insert(service); err != nil {
			return errors.WithStack(err)
		}

		if service.IsPg() {
			if err = svc.PostgreSQL.AddPostgresExporter(ctx, tx, svc.PostgreSQLServiceFromRDSService(service), username, password); err != nil {
				return err
			}
		} else {
			if err = svc.addMySQLdExporter(ctx, tx, service, username, password); err != nil {
				return err
			}
		}

		if err = svc.addRDSExporter(ctx, tx, service, node); err != nil {
			return err
		}
		if err = svc.addQanAgent(ctx, tx, service, node, username, password); err != nil {
			return err
		}
		if !service.IsPg() {
			ssl, err := svc.isSSLUsed(ctx, service, username, password)
			if err != nil {
				return err
			}
			if err = svc.addToolAgent(ctx, tx, node.Name, service, username, password, ssl); err != nil {
				return err
			}
		}

		return svc.ApplyPrometheusConfiguration(ctx, tx.Querier)
	})
}

func (svc *Service) Remove(ctx context.Context, id *InstanceID) error {
	if id.Name == "" {
		return status.Error(codes.InvalidArgument, "RDS instance name is not given.")
	}
	if id.Region == "" {
		return status.Error(codes.InvalidArgument, "RDS instance region is not given.")
	}

	var err error
	return svc.DB.InTransaction(func(tx *reform.TX) error {
		var node models.RDSNode
		if err = tx.SelectOneTo(&node, "WHERE type = ? AND name = ? AND region = ?", models.RDSNodeType, id.Name, id.Region); err != nil {
			if err == reform.ErrNoRows {
				return status.Errorf(codes.NotFound, "RDS instance %q not found in region %q.", id.Name, id.Region)
			}
			return errors.WithStack(err)
		}

		var service models.RDSService
		if err = tx.SelectOneTo(&service, "WHERE node_id = ? AND type = ?", node.ID, models.RDSServiceType); err != nil {
			return errors.WithStack(err)
		}

		// remove associations of the service and agents
		agentsForService, err := models.AgentsForServiceID(tx.Querier, service.ID)
		if err != nil {
			return err
		}
		for _, agent := range agentsForService {
			var deleted uint
			deleted, err = tx.DeleteFrom(models.AgentServiceView, "WHERE service_id = ? AND agent_id = ?", service.ID, agent.ID)
			if err != nil {
				return errors.WithStack(err)
			}
			if deleted != 1 {
				return errors.Errorf("expected to delete 1 record, deleted %d", deleted)
			}
		}

		// remove associations of the node and agents
		agentsForNode, err := models.AgentsForNodeID(tx.Querier, node.ID)
		if err != nil {
			return err
		}
		for _, agent := range agentsForNode {
			var deleted uint
			deleted, err = tx.DeleteFrom(models.AgentNodeView, "WHERE node_id = ? AND agent_id = ?", node.ID, agent.ID)
			if err != nil {
				return errors.WithStack(err)
			}
			if deleted != 1 {
				return errors.Errorf("expected to delete 1 record, deleted %d", deleted)
			}
		}

		// stop agents
		agents := make(map[int32]models.Agent, len(agentsForService)+len(agentsForNode))
		for _, agent := range agentsForService {
			agents[agent.ID] = agent
		}
		for _, agent := range agentsForNode {
			agents[agent.ID] = agent
		}
		for _, agent := range agents {
			switch agent.Type {
			case models.MySQLdExporterAgentType:
				a := models.MySQLdExporter{ID: agent.ID}
				if err = tx.Reload(&a); err != nil {
					return errors.WithStack(err)
				}
				if svc.MySQLdExporterPath != "" {
					if err = svc.Supervisor.Stop(ctx, models.NameForSupervisor(a.Type, *a.ListenPort)); err != nil {
						return err
					}
				}

			case models.PostgresExporterAgentType:
				a := models.PostgresExporter{ID: agent.ID}
				if err = tx.Reload(&a); err != nil {
					return errors.WithStack(err)
				}
				if svc.PostgreSQLExporterPath != "" {
					if err = svc.Supervisor.Stop(ctx, models.NameForSupervisor(a.Type, *a.ListenPort)); err != nil {
						return err
					}
				}

			case models.RDSExporterAgentType:
				a := models.RDSExporter{ID: agent.ID}
				if err = tx.Reload(&a); err != nil {
					return errors.WithStack(err)
				}

				// remove agent
				err = tx.Delete(&agent)
				if err != nil && err != sql.ErrNoRows {
					return errors.WithStack(err)
				}

				if svc.RDSExporterPath != "" {
					// update rds_exporter configuration
					config, err := svc.UpdateRDSExporterConfig(tx, id.Name)
					if err != nil {
						return err
					}

					// stop or restart rds_exporter
					name := models.NameForSupervisor(a.Type, *a.ListenPort)
					if err = svc.Supervisor.Stop(ctx, name); err != nil {
						return err
					}
					if len(config.Instances) > 0 {
						if err = svc.Supervisor.Start(ctx, svc.RDSExporterServiceConfig(&a)); err != nil {
							return err
						}
					}
				}

			case models.QanAgentAgentType:
				a := models.QanAgent{ID: agent.ID}
				if err = tx.Reload(&a); err != nil {
					return errors.WithStack(err)
				}
				if svc.SSM != nil {
					<-time.NewTimer(1 * time.Second).C // delay a little bit to avoid duplicate record in qan database
					if err = svc.SSM.RemoveQAN(ctx, &a, false); err != nil {
						return err
					}
				}

			case models.ToolAgentAgentType:
				a := models.FullAgent{ID: agent.ID}
				if err = tx.Reload(&a); err != nil {
					return errors.WithStack(err)
				}

				if err := svc.ToolAgent.Remove(ctx, node.Name); err != nil {
					return err
				}
			}
		}

		// remove agents
		for _, agent := range agents {
			if err = tx.Delete(&agent); err != nil && err != sql.ErrNoRows {
				return errors.WithStack(err)
			}
		}

		if err = tx.Delete(&service); err != nil {
			return errors.WithStack(err)
		}
		if err = tx.Delete(&node); err != nil {
			return errors.WithStack(err)
		}

		err = svc.ApplyPrometheusConfiguration(ctx, tx.Querier)
		if err != nil {
			return errors.WithStack(err)
		}

		// remove prometheus data
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logrus.WithField("component", "rds").Errorf("delete metrics data for %s failed: %+v", id.Name, r)
				}
			}()

			err := svc.Prometheus.RemoveNode(ctx, id.Name)
			if err != nil {
				logrus.WithField("component", "rds").Errorf("delete metrics data for %s failed: %+v", id.Name, err)
			}
		}()

		return nil
	})
}

// Restore configuration from database.
func (svc *Service) Restore(ctx context.Context, tx *reform.TX) error {
	nodes, err := tx.FindAllFrom(models.RDSNodeTable, "type", models.RDSNodeType)
	if err != nil {
		return errors.WithStack(err)
	}
	for _, n := range nodes {
		node := n.(*models.RDSNode)

		service := &models.RDSService{}
		if e := tx.SelectOneTo(service, "WHERE node_id = ? AND type = ?", node.ID, models.RDSServiceType); e != nil {
			return errors.WithStack(e)
		}

		agents, err := models.AgentsForServiceID(tx.Querier, service.ID)
		if err != nil {
			return err
		}

		for _, agent := range agents {
			switch agent.Type {
			case models.MySQLdExporterAgentType:
				a := &models.MySQLdExporter{ID: agent.ID}
				if err = tx.Reload(a); err != nil {
					return errors.WithStack(err)
				}
				if svc.MySQLdExporterPath != "" {
					name := models.NameForSupervisor(a.Type, *a.ListenPort)

					err := svc.Supervisor.Status(ctx, name)
					if err == nil {
						if err = svc.Supervisor.Stop(ctx, name); err != nil {
							return err
						}
					}

					dsn := models.MySQLDSN(*service.Address, *service.Port, *a.ServiceUsername, *a.ServicePassword)
					cfg := svc.mysqlExporterCfg(a, dsn)
					if err = svc.Supervisor.Start(ctx, cfg); err != nil {
						return err
					}
				}

			case models.PostgresExporterAgentType:
				a := &models.PostgresExporter{ID: agent.ID}
				if err = tx.Reload(a); err != nil {
					return errors.WithStack(err)
				}
				if svc.MySQLdExporterPath != "" {
					name := models.NameForSupervisor(a.Type, *a.ListenPort)

					err := svc.Supervisor.Status(ctx, name)
					if err == nil {
						if err = svc.Supervisor.Stop(ctx, name); err != nil {
							return err
						}
					}

					dsn := a.DSN(svc.PostgreSQLServiceFromRDSService(service))
					cfg := svc.PostgreSQL.PostgresExporterCfg(a, dsn)
					if err = svc.Supervisor.Start(ctx, cfg); err != nil {
						return err
					}
				}

			case models.RDSExporterAgentType:
				a := models.RDSExporter{ID: agent.ID}
				if err = tx.Reload(&a); err != nil {
					return errors.WithStack(err)
				}
				if svc.RDSExporterPath != "" {
					config, err := svc.UpdateRDSExporterConfig(tx)
					if err != nil {
						return err
					}

					if len(config.Instances) > 0 {
						name := models.NameForSupervisor(a.Type, *a.ListenPort)

						err := svc.Supervisor.Status(ctx, name)
						if err == nil {
							if err = svc.Supervisor.Stop(ctx, name); err != nil {
								return err
							}
						}

						if err = svc.Supervisor.Start(ctx, svc.RDSExporterServiceConfig(&a)); err != nil {
							return err
						}
					}
				}

			case models.QanAgentAgentType:
				a := models.QanAgent{ID: agent.ID}
				if err = tx.Reload(&a); err != nil {
					return errors.WithStack(err)
				}
				if svc.SSM != nil {
					name := models.NameForSupervisor(a.Type, *a.ListenPort)

					err := svc.Supervisor.Status(ctx, name)
					if err == nil {
						if err = svc.Supervisor.Stop(ctx, name); err != nil {
							return err
						}
					}

					// check underlying subsystem (mysql or postgresql) of RDS instance
					qanAgentSubsystem := "mysql"
					defaultQANConfig := defaultMySQLQANConfig
					for i := range agents {
						if agents[i].Type == models.PostgresExporterAgentType {
							qanAgentSubsystem = "postgresql"
							defaultQANConfig = defaultPostgreSQLQANConfig
							break
						}
					}

					// Installs new version of the script.
					if err = svc.SSM.RestoreQAN(ctx, name, models.QanAgentWithSubsystem{QanAgent: a, Subsystem: qanAgentSubsystem}, defaultQANConfig); err != nil {
						if _, ok := err.(ssm.QANCommandError); ok {
							// if it's a QAN command error, we should have already
							// restored the qan configs (although may not be perfectly),
							// one should check what happens on the qan-agent side, ssm-managed
							// should just continue on.
							logrus.WithField("component", "rds").Warnf("Got a QAN API error when restoring qan for %s: %s\n", node.Name, err.Error())
							return nil
						}
						return err
					}
				}

			case models.ToolAgentAgentType:
				if svc.ToolAgent != nil {
					a := models.FullAgent{ID: agent.ID}
					if err = tx.Reload(&a); err != nil {
						return errors.WithStack(err)
					}

					ssl, err := svc.isSSLUsed(ctx, service, *a.ServiceUsername, *a.ServicePassword)
					if err != nil {
						return errors.WithStack(err)
					}

					serviceName := svc.ToolAgent.ToolAgentServiceName(node.Name)
					if err := svc.Supervisor.Status(ctx, serviceName); err == nil {
						if err := svc.Supervisor.Stop(ctx, serviceName); err != nil {
							return err
						}
					}

					if err := svc.addToolAgent(ctx, nil, node.Name, service, *a.ServiceUsername, *a.ServicePassword, ssl); err != nil {
						return err
					}
				}
			}
		}
	}

	return nil
}

func (svc *Service) isSSLUsed(ctx context.Context, service *models.RDSService, username, password string) (bool, error) {
	db, err := sql.Open("mysql", models.MySQLDSN(*service.Address, *service.Port, username, password))
	if err != nil {
		return false, errors.WithStack(err)
	}
	defer db.Close()

	sqlCtx, cancel := context.WithTimeout(ctx, services.SQLCheckTimeout())
	defer cancel()

	var sslChip sql.NullString
	if err = db.QueryRowContext(sqlCtx, "SHOW SESSION STATUS LIKE 'Ssl_cipher'").Scan(&sslChip); err != nil {
		return false, errors.WithStack(err)
	}

	return sslChip.String != "", nil
}
