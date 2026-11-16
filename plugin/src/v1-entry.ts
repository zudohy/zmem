import { ZmemPlugin } from "./index";
import { createZmemServerPlugin } from "./server";

const serverPlugin = createZmemServerPlugin();

export default {
  id: "zmem",
  server: ZmemPlugin,
  setup: (context: Parameters<typeof serverPlugin.setup>[0]) =>
    serverPlugin.setup(context),
  effect: (context: Parameters<typeof serverPlugin.setup>[0]) =>
    serverPlugin.setup(context),
};
