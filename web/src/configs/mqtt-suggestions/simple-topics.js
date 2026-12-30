import { genClientToken } from "@/utils/generators";

export const simpleSubTopics = [
  {
    name: "All Downlink",
    code: "tio/{thingId}/down/+",
    forThing: true,
    suggested: true,
    qos: 0,
    topicResolver: ({ thingId }) => `tio/${thingId}/down/+`,
  },
  {
    name: "Shadow Get Reply",
    code: "tio/{thingId}/down/shadow_get_reply",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/down/shadow_get_reply`,
  },
  {
    name: "Shadow Update Reply",
    code: "tio/{thingId}/down/shadow_update_reply",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/down/shadow_update_reply`,
  },
  {
    name: "Shadow Desired",
    code: "tio/{thingId}/down/shadow_desired",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/down/shadow_desired`,
  },
  {
    name: "Direct Method Request",
    code: "tio/{thingId}/down/method_req",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/down/method_req`,
  },
  {
    name: "NTP Response",
    code: "tio/{thingId}/down/ntp_resp",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/down/ntp_resp`,
  },
  {
    name: "All Uplink",
    code: "tio/{thingId}/up/+",
    forServer: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/up/+`,
  },
  {
    name: "Device Event",
    code: "tio/{thingId}/event",
    forServer: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/event`,
  },
  {
    name: "Device Data",
    code: "tio/{thingId}/data",
    forServer: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/data`,
  },
  {
    name: "Presence",
    code: "$iothub/events/things/{thingId}/presence",
    forServer: true,
    topicResolver: ({ thingId }) => `$iothub/events/things/${thingId}/presence`,
  },
];

export const simplePubTopics = [
  {
    name: "Shadow Get",
    code: "tio/{thingId}/up/shadow_get",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/up/shadow_get`,
    payloadType: "JSON",
    payloadResolver: () => JSON.stringify({ type: "all" }, null, 2),
  },
  {
    name: "Shadow Update (Reported)",
    code: "tio/{thingId}/up/shadow_update",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/up/shadow_update`,
    payloadType: "JSON",
    payloadResolver: () => JSON.stringify({ state: {} }, null, 2),
  },
  {
    name: "Direct Method Response",
    code: "tio/{thingId}/up/method_resp",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/up/method_resp`,
    payloadType: "JSON",
    payloadResolver: () => JSON.stringify({ id: "", code: 200, data: {} }, null, 2),
  },
  {
    name: "NTP Request",
    code: "tio/{thingId}/up/ntp_req",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/up/ntp_req`,
    payloadType: "JSON",
    payloadResolver: () => JSON.stringify({ clientSendTime: Date.now() }, null, 2),
  },
  {
    name: "Device Event",
    code: "tio/{thingId}/event",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/event`,
    payloadType: "JSON",
    payloadResolver: () => JSON.stringify({}, null, 2),
  },
  {
    name: "Device Data",
    code: "tio/{thingId}/data",
    forThing: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/data`,
    payloadType: "JSON",
    payloadResolver: () => JSON.stringify({}, null, 2),
  },
  {
    name: "Shadow Desired",
    code: "tio/{thingId}/down/shadow_desired",
    forServer: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/down/shadow_desired`,
    payloadType: "JSON",
    payloadResolver: () =>
      JSON.stringify({ version: 1, name: "", value: null }, null, 2),
  },
  {
    name: "Direct Method Request",
    code: "tio/{thingId}/down/method_req",
    forServer: true,
    topicResolver: ({ thingId }) => `tio/${thingId}/down/method_req`,
    payloadType: "JSON",
    payloadResolver: () =>
      JSON.stringify({ id: genClientToken(), method: "", data: {} }, null, 2),
  },
];
