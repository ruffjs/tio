import client from "./client";
import querystring from "querystring";

export const queryShadows = ({ pageIndex, pageSize, query }) =>
  client.http.post(
    `api/v1/things/shadows/query?${querystring.stringify({
      pageIndex,
      pageSize,
    })}`,
    {
      query,
    }
  );

export const getDefaultShadow = (thingId) =>
  client.http.get(`/api/v1/things/${thingId}/shadows/default`);

export const setShadowDesired = (thingId, payload) =>
  client.http.put(
    `api/v1/things/${encodeURIComponent(thingId)}/shadows/default/state/desired`,
    payload
  );

export const setShadowTags = (thingId, tags) =>
  client.http.put(
    `api/v1/things/${encodeURIComponent(thingId)}/shadows/tags`,
    { tags }
  );

export const invokeDirectMethod = (thingId, name, payload) => {
  const timeoutSec = Math.max(20, Number(payload?.respTimeout || 0) + 5);
  return client.http.post(
    `api/v1/things/${encodeURIComponent(thingId)}/methods/${encodeURIComponent(name)}`,
    payload,
    { timeout: timeoutSec * 1000 }
  );
};
