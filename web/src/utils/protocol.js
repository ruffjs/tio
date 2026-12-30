export const getDeployProtocolMode = (tioConfig) => {
  const mode = tioConfig?.protocol?.mode;
  if (mode === "simple" || mode === "dual" || mode === "legacy") {
    return mode;
  }
  return "legacy";
};

export const getDeployDefaultEncoding = (tioConfig) => {
  const encoding = tioConfig?.protocol?.defaultEncoding;
  return encoding === "cbor" ? "cbor" : "json";
};

export const resolveThingProtocol = (thingId, things, tioConfig) => {
  const mode = getDeployProtocolMode(tioConfig);
  if (mode === "simple") return "simple";
  if (mode === "legacy") return "legacy";
  const thing = Array.isArray(things)
    ? things.find((item) => item.thingId === thingId)
    : null;
  return thing?.messageProtocol === "simple" ? "simple" : "legacy";
};

export const resolveThingEncoding = (thingId, things, tioConfig) => {
  const thing = Array.isArray(things)
    ? things.find((item) => item.thingId === thingId)
    : null;
  return thing?.payloadEncoding || getDeployDefaultEncoding(tioConfig);
};
