import client from "./client";

export const getNATSOverview = (range) =>
  client.http.get(`api/v1/nats/overview`, { params: { range } });

export const getBrokerConnections = (params) =>
  client.http.get(`api/v1/mqttBroker/monitor/connections`, { params });

export const getBrokerConnection = (cid) =>
  client.http.get(`api/v1/mqttBroker/monitor/connections/${cid}`);
