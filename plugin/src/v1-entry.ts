import { MemoryCorePlugin } from "./index";
import { createMemoryCoreServerPlugin } from "./server";

const serverPlugin = createMemoryCoreServerPlugin();

export default {
  id: "memory-core",
  server: MemoryCorePlugin,
  setup: (context: Parameters<typeof serverPlugin.setup>[0]) =>
    serverPlugin.setup(context),
  effect: (context: Parameters<typeof serverPlugin.setup>[0]) =>
    serverPlugin.setup(context),
};
