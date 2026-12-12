package main

import (
	"fmt"
	"strings"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/etcd"
)

type preflightReport struct {
	Endpoints     []string `json:"endpoints"`
	ClusterID     string   `json:"cluster_id"`
	Versions      []string `json:"versions"`
	Keys          *int64   `json:"namespace_keys"`
	FileEndpoints bool     `json:"file_endpoints"`
}

// 建群预检禁止隐式默认地址。连接文件和命令行同时提供地址时必须一致。
// 只返回已验证的地址、版本和键数量，不回显连接凭据或业务内容。
func (t *cmdAdmin) preflightEtcd(user string) (*preflightReport, error) {
	if t.product != "" {
		if err := models.ValidateProduct(t.product); err != nil {
			return nil, err
		}
	}
	cfg, hasFileEndpoints, err := t.coordinator.BuildForPreflight()
	if err != nil {
		return nil, err
	}
	report := &preflightReport{Endpoints: cfg.Endpoints, FileEndpoints: hasFileEndpoints}
	if user != "" {
		name, password, ok := strings.Cut(user, ":")
		if !ok || name == "" || password == "" {
			return nil, fmt.Errorf("invalid CODIS_ETCDCTL_USER")
		}
		cfg.Username = name
		cfg.Password = etcd.Secret(password)
	}
	c, err := etcd.NewWithOptions(cfg, etcd.Options{RequireAllEndpoints: true})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	id, versions := c.InitialEndpointVersions()
	report.ClusterID = fmt.Sprintf("%x", id)
	report.Versions = versions
	if t.product != "" {
		count, err := c.CountPrefix(models.ProductDir(t.product) + "/")
		if err != nil {
			return nil, err
		}
		report.Keys = &count
	}
	return report, nil
}
