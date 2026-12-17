package migration

// minecraftMCPProven maps an advertised minecraft-mcp-paper tool to the test
// that proves it. Add an entry only together with the named test:
// TestCapabilityRegistryNamesRealTests guards both directions. A capability
// without an entry keeps the bridge out of the default bridge set.
//
// This is the real source the gates read (MinecraftMCPProven). It is empty
// until an inspection tool actually has a proving test.
var minecraftMCPProven = map[string]string{}

// MinecraftMCPProven returns a copy of the proving-test registry.
func MinecraftMCPProven() map[string]string {
	out := make(map[string]string, len(minecraftMCPProven))
	for k, v := range minecraftMCPProven {
		out[k] = v
	}
	return out
}
