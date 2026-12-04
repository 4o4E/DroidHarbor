package main

import (
	"encoding/json"
	"net/http"
)

type callerDevice struct {
	DeviceID        string   `json:"deviceId"`
	DisplayName     string   `json:"displayName"`
	Tags            []string `json:"tags"`
	ConnectionState string   `json:"connectionState"`
	AllocationState string   `json:"allocationState"`
}

type callerDevices struct {
	Devices        []callerDevice `json:"devices"`
	DiscoveryReady bool           `json:"discoveryReady"`
}

func listDevices(args []string) (callerDevices, *commandFailure) {
	var result callerDevices
	if len(args) != 0 {
		return result, &commandFailure{Code: "INVALID_ARGUMENT", Message: "devices 不接受额外参数", exitCode: 2}
	}
	config, failure := readClientConfig()
	if failure != nil {
		return result, failure
	}
	api, failure := newAPI(config.server)
	if failure != nil {
		return result, failure
	}
	defer api.client.CloseIdleConnections()
	data, status, requestID, err := api.do(http.MethodGet, "/devices", nil, map[string]string{"Authorization": "Bearer " + config.token})
	if err != nil {
		return result, &commandFailure{Code: "CONNECTION_FAILED", Message: err.Error(), exitCode: 4}
	}
	if status != http.StatusOK {
		return result, httpFailure(data, status, requestID)
	}
	if json.Unmarshal(data, &result) != nil || result.Devices == nil {
		return callerDevices{}, &commandFailure{Code: "INVALID_RESPONSE", Message: "平台未返回有效的设备列表", RequestID: requestID, exitCode: 4}
	}
	for _, device := range result.Devices {
		if device.DeviceID == "" || device.DisplayName == "" || device.ConnectionState == "" || device.AllocationState == "" {
			return callerDevices{}, &commandFailure{Code: "INVALID_RESPONSE", Message: "设备摘要缺少 ID、名称或状态", RequestID: requestID, exitCode: 4}
		}
	}
	return result, nil
}
