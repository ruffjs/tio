import client from "./client";

export const getMQTTOverview = (range) =>
  client.http.get(`api/v1/mqttBroker/embed/overview`, { params: { range } });

export const getMQTTClients = (params) =>
  client.http.get(`api/v1/mqttBroker/embed/clients`, { params });

export const getMQTTClient = (id) =>
  client.http.get(`api/v1/mqttBroker/embed/clients/${encodeURIComponent(id)}`);
