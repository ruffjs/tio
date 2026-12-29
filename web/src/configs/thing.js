// 创建可复用的配置生成函数
export const createMetaFields = (t) => [
  {
    key: "thingId",
    label: t('things.thingId'),
    type: "string",
  },
  {
    key: "enabled",
    label: t('things.enabled'),
    type: "boolean",
  },
  {
    key: "authType",
    label: t('things.authType'),
    tips: "",
    type: "tag",
  },
  {
    key: "authValue",
    label: t('things.authValue'),
    type: "password",
  },
  {
    key: "messageProtocol",
    label: t('things.messageProtocol'),
    type: "string",
  },
  {
    key: "payloadEncoding",
    label: t('things.payloadEncoding'),
    type: "string",
  },
  {
    key: "createdAt",
    label: t('things.createdAt'),
    type: "time",
  },
];
