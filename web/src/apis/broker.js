import client from "./client";

export const getBrokerOverview = (params) =>
  client.http.get(`api/v1/mqttBroker/monitor/overview`, { params });

export const getBrokerConnections = (params) =>
  client.http.get(`api/v1/mqttBroker/monitor/connections`, { params });

export const getBrokerConnection = (cid, params) =>
  client.http.get(`api/v1/mqttBroker/monitor/connections/${cid}`, { params });
