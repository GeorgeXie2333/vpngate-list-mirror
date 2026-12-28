import {dispatchRender, serve} from "./core.mjs";

export default {
  async scheduled(controller, env) {
    console.log(JSON.stringify({status: "started", scheduled_time: controller.scheduledTime, cron: controller.cron}));
    try {
      console.log(JSON.stringify(await dispatchRender(controller, env)));
    } catch (error) {
      console.error(JSON.stringify({status: "failed", slot: Math.floor(controller.scheduledTime / 1800000),
        error: error?.message ?? String(error)}));
      throw error;
    }
  },
  async fetch(request, env) {
    return serve(request, env);
  }
};
