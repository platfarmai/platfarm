<script setup>
// 商户中心「开通收款」：和运营台的进件页是同一套表单，只是接口走 /portal/applyments，
// 且不显示审核、同步渠道、费率与优惠费率活动这些平台才能动的东西。
import Applyments from "./Applyments.vue";
</script>

<template>
  <Applyments merchant />
</template>
