package pipeline

import "memory-core/internal/domain"

var (
	aliceEntity     = domain.EntityRef{ID: "ent-alice", Name: "Alice", Type: domain.EntityPerson}
	acmeEntity      = domain.EntityRef{ID: "ent-acme", Name: "Acme", Type: domain.EntityOrganization}
	bobEntity       = domain.EntityRef{ID: "ent-bob", Name: "Bob", Type: domain.EntityPerson}
	beijingZHEntity = domain.EntityRef{ID: "ent-beijing-zh", Name: "北京", Type: domain.EntityPlace}
)
