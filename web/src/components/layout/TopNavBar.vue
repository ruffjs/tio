<template>
  <div class="nav-container" :class="{ compact }">
    <div v-if="compact" class="mobile-brand">
      <img class="mobile-brand-logo" :src="tioLogoUrl" alt="" aria-hidden="true" />
      <span class="mobile-brand-title">{{ mobileTitle }}</span>
    </div>
    <div class="nav-buttons">
      <button
        type="button"
        v-if="isList"
        class="nav-button"
        :title="compact ? $t('nav.addThing') : undefined"
        :aria-label="compact ? $t('nav.addThing') : undefined"
        @click="handleShowAddingForm"
      >
        <el-icon><CirclePlusFilled /></el-icon><span v-if="!compact">{{ $t('nav.addThing') }}</span>
      </button>
      <template v-if="!compact">
        <span v-if="isList" class="nav-divider" aria-hidden="true"></span>
        <div class="nav-utilities">
          <button
            type="button"
            class="nav-icon-button"
            :title="`${themeLabel} → ${nextThemeMode}`"
            :aria-label="themeLabel"
            @click="toggleTheme"
          >
            <el-icon>
              <Monitor v-if="themeMode === 'auto'" />
              <Sunny v-else-if="themeMode === 'dark'" />
              <Moon v-else />
            </el-icon>
          </button>
          <LanguageSwitcher class="nav-icon-button" />
          <button
            type="button"
            class="nav-icon-button danger"
            :title="$t('nav.logOut')"
            :aria-label="$t('nav.logOut')"
            @click="handleLogOut"
          >
            <svg class="logout-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4" />
              <polyline points="16 17 21 12 16 7" />
              <line x1="21" y1="12" x2="9" y2="12" />
            </svg>
          </button>
        </div>
      </template>
    </div>
  </div>
  <AddThingForm v-if="isAdding" @close="handleCloseDialogs" />
</template>

<script setup>
import { computed, defineAsyncComponent, ref } from "vue";
import { useStore } from "vuex";
import { useRouter } from "vue-router";
import { useI18n } from "vue-i18n";
import LanguageSwitcher from "@/components/common/LanguageSwitcher.vue";
import useThingsAndShadows from "@/reactives/useThingsAndShadows";
import useTheme from "@/reactives/useTheme";

const AddThingForm = defineAsyncComponent(() => import("./AddThingForm.vue"));

defineProps({
  compact: Boolean,
});

const store = useStore();
const router = useRouter();
const { t } = useI18n();
const { route } = useThingsAndShadows();
const { themeMode, themeLabel, nextThemeMode, toggleTheme } = useTheme();
const isList = computed(() => route.name === "List");
const publicPath = import.meta.env.BASE_URL.endsWith("/")
  ? import.meta.env.BASE_URL
  : `${import.meta.env.BASE_URL}/`;
const tioLogoUrl = `${publicPath}tio-logo.svg`;
const mobileTitle = computed(() => {
  if (route.name === "Thing") {
    return String(route.params.thingId || t("things.navTitle"));
  }
  if (route.name === "Rule") return t("rules.navTitle");
  if (route.name === "Broker") return t("broker.navTitle");
  return t("things.navTitle");
});

const isAdding = ref(false);

const handleShowAddingForm = () => {
  isAdding.value = true;
};

const handleCloseDialogs = () => {
  isAdding.value = false;
};

const handleLogOut = () => {
  localStorage.setItem("$tiopg/user/auth", "");
  store.commit("user/setState", { auth: "" });
  router.push("/login");
};
</script>

<style scoped lang="scss">
.nav-container {
  display: flex;
  justify-content: space-between;
  height: 58px;
  color: var(--tio-text);
  user-select: none;

  .nav-buttons {
    flex: 1;
    display: flex;
    flex-direction: row;
    justify-content: flex-end;
    align-items: center;
    height: 58px;
    padding: 10px 18px;
    gap: 10px;

    .nav-divider {
      width: 1px;
      height: 16px;
      background: var(--tio-line);
    }

    .nav-utilities {
      display: inline-flex;
      align-items: center;
      gap: 2px;
    }

    .nav-icon-button {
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
      transition: background-color 0.16s ease, color 0.16s ease;

      &:hover {
        background: var(--tio-surface-soft);
        color: var(--tio-text-strong);
      }

      &.danger:hover {
        background: rgba(239, 68, 68, 0.14);
        color: #f87171;
      }

      .el-icon {
        font-size: 16px;
      }

      .logout-icon {
        width: 16px;
        height: 16px;
      }
    }

    .nav-button {
      display: flex;
      flex-direction: row;
      justify-content: center;
      align-items: center;
      min-height: 34px;
      padding: 0 10px;
      border: 1px solid var(--tio-line);
      border-radius: var(--tio-radius);
      background: transparent;
      color: var(--tio-text);
      font-size: 12px;
      font-weight: 650;
      white-space: nowrap;
      cursor: pointer;
      transition: background-color 0.18s ease, border-color 0.18s ease, color 0.18s ease;

      &:hover {
        border-color: var(--tio-accent-strong);
        background: var(--tio-accent-soft);
        color: var(--tio-text-strong);
      }

      &.danger {
        color: var(--tio-danger);
      }

      .el-icon {
        font-size: 14px;
        margin-right: 4px;
      }
    }
  }

  .mobile-brand {
    display: flex;
    align-items: center;
    gap: 8px;
    flex: 1;
    min-width: 0;
    padding: 0 6px;

    .mobile-brand-logo {
      width: 22px;
      height: 22px;
      flex: 0 0 auto;
    }

    .mobile-brand-title {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      color: var(--tio-text-strong);
      font-size: 15px;
      font-weight: 700;
    }
  }

  &.compact {
    height: 52px;

    .nav-buttons {
      flex: 0 0 auto;
      height: 52px;
      padding: 4px;
      gap: 0;
    }

    .nav-button {
      width: 44px;
      height: 44px;
      min-height: 44px;
      padding: 0;

      .el-icon {
        margin-right: 0;
        font-size: 18px;
      }
    }
  }
}
</style>
