<template>
  <button
    type="button"
    class="language-switcher"
    :title="nextLanguage"
    :aria-label="nextLanguage"
    @click="toggleLanguage"
  >
    {{ currentLanguage }}
  </button>
</template>

<script setup>
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'

const { locale } = useI18n()

// 按钮上显示当前语言，点击切到另一种
const currentLanguage = computed(() => (locale.value === 'zh' ? '中' : 'EN'))
const nextLanguage = computed(() => (locale.value === 'zh' ? 'English' : '中文'))

const toggleLanguage = () => {
  locale.value = locale.value === 'zh' ? 'en' : 'zh'
  localStorage.setItem('tio-language', locale.value)
}
</script>

<style scoped lang="scss">
.language-switcher {
  font-size: 12px;
  font-weight: 700;
  letter-spacing: 0.02em;
}
</style>
