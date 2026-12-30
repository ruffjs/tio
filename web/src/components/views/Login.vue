<template>
  <div class="login-view" :data-login-theme="effectiveTheme">
    <div class="login-utilities">
      <LanguageSwitcher class="login-utility-btn" />
      <button
        class="login-utility-btn"
        type="button"
        @click="toggleTheme"
        :title="`Switch to ${nextThemeMode}`"
        :aria-label="`Switch to ${nextThemeMode}`"
      >
        <el-icon>
          <Monitor v-if="themeMode === 'auto'" />
          <Sunny v-else-if="themeMode === 'dark'" />
          <Moon v-else />
        </el-icon>
      </button>
    </div>

    <div class="login-shell">
      <main class="login-card">
        <header class="login-brand">
          <img class="login-logo" :src="tioLogoUrl" alt="TIO" />
          <h1>TIO Playground</h1>
        </header>

        <el-form
          ref="formRef"
          :model="form"
          :rules="rules"
          class="login-form"
          @submit.prevent="submitForm"
        >
          <el-form-item prop="user">
            <el-input
              v-model.trim="form.user"
              :placeholder="$t('login.username')"
              :aria-label="$t('login.username')"
              autocomplete="username"
            >
              <template #prefix>
                <el-icon><User /></el-icon>
              </template>
            </el-input>
          </el-form-item>

          <el-form-item prop="pass">
            <el-input
              v-model="form.pass"
              type="password"
              show-password
              :placeholder="$t('login.password')"
              :aria-label="$t('login.password')"
              autocomplete="current-password"
            >
              <template #prefix>
                <el-icon><Lock /></el-icon>
              </template>
            </el-input>
          </el-form-item>

          <el-form-item class="login-submit-item">
            <el-button
              class="login-submit"
              type="primary"
              native-type="submit"
              :loading="loading"
            >
              {{ $t('login.login') }}
            </el-button>
          </el-form-item>
        </el-form>
      </main>

      <div class="login-endpoint">
        <button
          type="button"
          class="login-endpoint-toggle"
          @click="showAdvanced = !showAdvanced"
        >
          <span class="login-endpoint-key">{{ $t('login.host') }}</span>
          <span class="login-endpoint-sep">·</span>
          <span class="login-endpoint-val">{{ endpointDisplay }}</span>
          <el-icon class="login-endpoint-chevron">
            <ArrowDown v-if="showAdvanced" />
            <ArrowRight v-else />
          </el-icon>
        </button>

        <div v-if="showAdvanced" class="login-endpoint-panel">
          <el-input
            v-model.trim="form.host"
            clearable
            :placeholder="$t('login.hostPlaceholder')"
            :aria-label="$t('login.host')"
            autocomplete="off"
            @keyup.enter="submitForm"
          >
            <template #prefix>
              <el-icon><Link /></el-icon>
            </template>
          </el-input>
          <div class="login-host-hint">{{ $t('login.hostHint') }}</div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { computed, reactive, ref } from "vue";
import { useRouter } from "vue-router";
import { useStore } from "vuex";
import { useI18n } from "vue-i18n";
import { ElNotification } from "element-plus";
import { getUri, recreateClient } from "@/apis";
import LanguageSwitcher from "@/components/common/LanguageSwitcher.vue";
import useThingsAndShadows from "@/reactives/useThingsAndShadows";
import useTheme from "@/reactives/useTheme";

defineOptions({
  name: "Login",
  inheritAttrs: false,
});

const { t } = useI18n();
const { effectiveTheme, themeMode, nextThemeMode, toggleTheme } = useTheme();
const publicPath = import.meta.env.BASE_URL.endsWith("/")
  ? import.meta.env.BASE_URL
  : `${import.meta.env.BASE_URL}/`;
const tioLogoUrl = `${publicPath}tio-logo.svg`;

const loading = ref(false);
const checkName = (_rule, value, callback) => {
  if (!value) {
    return callback(new Error(t("login.usernameRequired")));
  } else {
    callback();
  }
};
const validatePass = (_rule, value, callback) => {
  if (value === "") {
    callback(new Error(t("login.passwordRequired")));
  } else {
    callback();
  }
};
const rules = reactive({
  user: [{ validator: checkName, trigger: "blur" }],
  pass: [{ validator: validatePass, trigger: "blur" }],
});

const store = useStore();
const router = useRouter();
const { updateThings } = useThingsAndShadows();
const formRef = ref();
const savedHost = localStorage.getItem("$tiopg/client/url") || "/";
const showAdvanced = ref(savedHost !== "/");
const form = reactive({
  host: savedHost,
  user: "admin",
  pass: "",
});

const endpointDisplay = computed(() => {
  const h = form.host.trim();
  return h && h !== "/" ? h : t("login.currentOrigin");
});

const submitForm = async () => {
  if (!formRef.value || loading.value) return;
  try {
    const valid = await formRef.value.validate();
    if (valid) {
      console.log("submit!");
      loading.value = true;

      const targetHost = form.host.trim() || "/";
      if (targetHost !== getUri()) {
        recreateClient(targetHost);
      }

      const base = `${form.user}:${form.pass}`;
      const auth = `Basic ${btoa(base)}`;
      localStorage.setItem("$tiopg/user/auth", auth);
      store.commit("user/setState", { auth });
      if (await updateThings()) {
        router.push("/");
      } else {
        ElNotification({
          title: t("login.loginFailed"),
          message: t("login.loginFailedDesc"),
          type: "error",
        });
      }
    }
  } catch (error) {
    console.error("validate error!", error);
  } finally {
    loading.value = false;
  }
};
</script>

<style scoped lang="scss">
.login-view {
  --login-card-shadow: 0 8px 24px rgba(0, 0, 0, 0.22);

  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  min-height: 100vh;
  min-height: 100dvh;
  padding: 48px 20px 64px;
  overflow: hidden;
  background-color: var(--tio-bg);

  &::before {
    content: "";
    position: absolute;
    inset: 0;
    z-index: 0;
    opacity: 0.45;
    pointer-events: none;
    background-image: radial-gradient(var(--tio-border) 1px, transparent 1px);
    background-size: 24px 24px;
    mask-image: radial-gradient(ellipse 70% 65% at 50% 50%, #000 35%, transparent 100%);
    -webkit-mask-image: radial-gradient(ellipse 70% 65% at 50% 50%, #000 35%, transparent 100%);
  }
}

.login-view[data-login-theme="light"] {
  --login-card-shadow: 0 2px 12px rgba(41, 46, 44, 0.05);
}

.login-utilities {
  position: absolute;
  top: max(20px, env(safe-area-inset-top));
  right: max(20px, env(safe-area-inset-right));
  z-index: 2;
  display: flex;
  align-items: center;
  gap: 6px;
}

.login-utility-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  padding: 0;
  border: 0;
  border-radius: var(--tio-radius);
  background: transparent;
  color: var(--tio-muted);
  cursor: pointer;
  transition: background-color 0.15s ease, color 0.15s ease;

  &:hover {
    background: var(--tio-surface-soft);
    color: var(--tio-text-strong);
  }
}

.login-shell {
  position: relative;
  z-index: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  width: min(400px, 100%);
}

.login-card {
  width: 100%;
  padding: 36px 36px 36px;
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius-lg);
  background: var(--tio-surface);
  color: var(--tio-text);
  box-shadow: var(--login-card-shadow);
}

.login-brand {
  display: flex;
  flex-direction: row;
  align-items: center;
  justify-content: center;
  gap: 10px;
  margin-bottom: 28px;
  text-align: center;

  h1 {
    margin: 0;
    color: var(--tio-text-strong);
    font-size: 19px;
    font-weight: 600;
    letter-spacing: -0.02em;
    line-height: 1.2;
  }
}

.login-logo {
  width: 32px;
  height: 32px;
  display: block;
}

.login-form {
  :deep(.el-form-item) {
    margin-bottom: 18px;
  }

  :deep(.el-input__wrapper) {
    min-height: 42px;
    padding: 1px 12px;
    border-radius: var(--tio-radius);
  }

  :deep(.el-input__prefix) {
    color: var(--tio-muted);
  }

  .login-submit-item {
    margin-top: 24px;
    margin-bottom: 0;
  }

  .login-submit {
    width: 100%;
    min-height: 42px;
    border-radius: var(--tio-radius);
    font-weight: 600;
  }
}

.login-endpoint {
  display: flex;
  flex-direction: column;
  align-items: center;
  width: 100%;
  margin-top: 16px;
}

.login-endpoint-toggle {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 5px;
  max-width: 100%;
  padding: 4px 10px;
  border: 0;
  border-radius: var(--tio-radius);
  background: transparent;
  color: var(--tio-muted);
  font-size: 12px;
  cursor: pointer;
  transition: color 0.15s ease;

  &:hover {
    color: var(--tio-text-strong);
  }
}

.login-endpoint-key {
  flex: 0 0 auto;
  font-weight: 500;
}

.login-endpoint-sep {
  opacity: 0.55;
}

.login-endpoint-val {
  overflow: hidden;
  font-family: var(--tio-mono);
  font-size: 11.5px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.login-endpoint-chevron {
  flex: 0 0 auto;
}

.login-endpoint-panel {
  width: 100%;
  margin-top: 12px;
  padding: 16px 18px;
  border: 1px solid var(--tio-border);
  border-radius: var(--tio-radius-lg);
  background: var(--tio-surface);
  box-shadow: var(--login-card-shadow);

  :deep(.el-input__wrapper) {
    min-height: 40px;
    padding: 1px 12px;
    border-radius: var(--tio-radius);
  }

  :deep(.el-input__prefix) {
    color: var(--tio-muted);
  }
}

.login-host-hint {
  margin-top: 8px;
  color: var(--tio-muted);
  font-size: 12px;
  line-height: 1.45;
}

@media (max-width: 520px) {
  .login-card {
    padding: 28px 24px 28px;
  }
}
</style>
