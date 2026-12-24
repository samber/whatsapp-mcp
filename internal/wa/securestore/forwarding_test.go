package securestore_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"strings"
	"testing"

	wastore "go.mau.fi/whatsmeow/store"

	"github.com/samber/whatsapp-mcp/internal/wa/securestore"
)

// ifaceDeviceContainer is the one interface the Container wrapper, not the
// Store wrapper, implements.
const ifaceDeviceContainer = "DeviceContainer"

// overridden lists, per whatsmeow store interface, the methods the wrapper
// declares itself: each reads or writes one of the encrypted blob columns,
// except GetOrGenPreKeys and GenOnePreKey, overridden for commit batching and
// mutual exclusion (pre-keys stay in clear).
var overridden = map[string][]string{
	"SessionStore":         {"GetSession", "GetManySessions", "PutSession", "PutManySessions"},
	"PreKeyStore":          {"GetOrGenPreKeys", "GenOnePreKey"},
	"SenderKeyStore":       {"PutSenderKey", "GetSenderKey"},
	"AppStateSyncKeyStore": {"PutAppStateSyncKey", "GetAppStateSyncKey", "GetAllAppStateSyncKeys"},
	"MsgSecretStore":       {"PutMessageSecrets", "PutMessageSecret", "GetMessageSecret"},
	"PrivacyTokenStore":    {"PutPrivacyTokens", "GetPrivacyToken"},
	"NCTSaltStore":         {"PutNCTSalt", "GetNCTSalt"},
	ifaceDeviceContainer:   {"PutDevice"},
}

// passThrough lists the methods left to whatsmeow, each checked to read or
// write no encrypted column in Go (the two pre-key generators are overridden
// above, for commit batching and mutual exclusion, not encryption): they touch addresses, ids, counters,
// public keys, names or settings, or copy or delete blobs in SQL without
// reading them. LIDStore is not whatsmeow's own: Device.LIDs is replaced by the
// account's store (store.AccountLIDs, held by accountLIDs, which embeds it and
// declares none of these methods), because whatsmeow's is one map for every
// account. It holds phone numbers, never key material, so nothing is sealed.
var passThrough = map[string][]string{
	"IdentityStore":        {"PutIdentity", "DeleteAllIdentities", "DeleteIdentity", "IsTrustedIdentity"},
	"SessionStore":         {"HasSession", "DeleteAllSessions", "DeleteSession", "MigratePNToLID"},
	"PreKeyStore":          {"GetPreKey", "RemovePreKey", "MarkPreKeysAsUploaded", "UploadedPreKeyCount"},
	"AppStateSyncKeyStore": {"GetLatestAppStateSyncKeyID"},
	"AppStateStore": {
		"PutAppStateVersion", "GetAppStateVersion", "DeleteAppStateVersion",
		"PutAppStateMutationMACs", "DeleteAppStateMutationMACs", "GetAppStateMutationMAC",
	},
	"ContactStore": {
		"PutPushName", "PutBusinessName", "PutContactName", "PutAllContactNames",
		"PutManyRedactedPhones", "GetContact", "GetAllContacts",
	},
	"ChatSettingsStore": {
		"PutMutedUntil", "PutPinned", "PutArchived", "PutWASARootSecretID", "GetWASARootSecretID", "GetChatSettings",
	},
	"PrivacyTokenStore": {"DeleteExpiredPrivacyTokens"},
	"NCTSaltStore":      {"DeleteNCTSalt"},
	"EventBuffer": {
		"GetBufferedEvent", "PutBufferedEvent", "DoDecryptionTxn", "ClearBufferedEventPlaintext",
		"DeleteOldBufferedHashes", "GetOutgoingEvent", "AddOutgoingEvent", "DeleteOldOutgoingEvents",
	},
	"LIDStore":           {"PutManyLIDMappings", "PutLIDMapping", "GetPNForLID", "GetLIDForPN", "GetManyLIDsForPNs"},
	ifaceDeviceContainer: {"DeleteDevice"},
}

// storeInterfaces are every interface a Device holds a store for, by name.
var storeInterfaces = map[string]reflect.Type{
	"IdentityStore":        reflect.TypeFor[wastore.IdentityStore](),
	"SessionStore":         reflect.TypeFor[wastore.SessionStore](),
	"PreKeyStore":          reflect.TypeFor[wastore.PreKeyStore](),
	"SenderKeyStore":       reflect.TypeFor[wastore.SenderKeyStore](),
	"AppStateSyncKeyStore": reflect.TypeFor[wastore.AppStateSyncKeyStore](),
	"AppStateStore":        reflect.TypeFor[wastore.AppStateStore](),
	"ContactStore":         reflect.TypeFor[wastore.ContactStore](),
	"ChatSettingsStore":    reflect.TypeFor[wastore.ChatSettingsStore](),
	"MsgSecretStore":       reflect.TypeFor[wastore.MsgSecretStore](),
	"PrivacyTokenStore":    reflect.TypeFor[wastore.PrivacyTokenStore](),
	"NCTSaltStore":         reflect.TypeFor[wastore.NCTSaltStore](),
	"EventBuffer":          reflect.TypeFor[wastore.EventBuffer](),
	"LIDStore":             reflect.TypeFor[wastore.LIDStore](),
	ifaceDeviceContainer:   reflect.TypeFor[wastore.DeviceContainer](),
}

// receiverName returns the receiver type name of a method declaration, "" for
// a plain function or an unusual receiver.
func receiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}

	recv := fn.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}

	if ident, ok := recv.(*ast.Ident); ok {
		return ident.Name
	}

	return ""
}

// declaredMethods parses the package's non-test sources and returns the
// exported methods declared on each receiver type: promoted methods do not
// appear there, so the set is exactly what the wrapper overrides.
func declaredMethods(t *testing.T) map[string]map[string]bool {
	t.Helper()

	fset := token.NewFileSet()
	out := map[string]map[string]bool{}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() {
				continue
			}

			if recv := receiverName(fn); recv != "" {
				if out[recv] == nil {
					out[recv] = map[string]bool{}
				}

				out[recv][fn.Name.Name] = true
			}
		}
	}

	return out
}

// receiverOf names the wrapper type that implements iface.
func receiverOf(iface string) string {
	if iface == ifaceDeviceContainer {
		return "Container"
	}

	return "Store"
}

// checkListed fails unless every method of typ is listed exactly once, as
// overridden or as pass-through, and every listed name still exists.
func checkListed(t *testing.T, iface string, typ reflect.Type) {
	t.Helper()

	listed := map[string]int{}
	for _, m := range append(append([]string{}, overridden[iface]...), passThrough[iface]...) {
		listed[m]++
	}

	for m := range typ.Methods() {
		switch listed[m.Name] {
		case 0:
			t.Errorf("%s.%s is neither overridden nor listed as pass-through: check whether it touches an encrypted column", iface, m.Name)
		case 1:
		default:
			t.Errorf("%s.%s is listed twice", iface, m.Name)
		}
	}

	for m := range listed {
		if _, ok := typ.MethodByName(m); !ok {
			t.Errorf("%s.%s is listed but whatsmeow no longer has it", iface, m)
		}
	}
}

// checkDeclared fails unless the wrapper declares exactly the overridden
// methods of iface and none of its pass-through ones.
func checkDeclared(t *testing.T, iface string, declared map[string]map[string]bool) {
	t.Helper()

	recv := receiverOf(iface)
	for _, m := range overridden[iface] {
		if !declared[recv][m] {
			t.Errorf("%s.%s is listed as overridden but %s does not declare it", iface, m, recv)
		}
	}

	for _, m := range passThrough[iface] {
		if declared[recv][m] {
			t.Errorf("%s.%s is listed as pass-through but %s declares it", iface, m, recv)
		}
	}
}

func TestSecureStore_ForwardsEveryMethod(t *testing.T) {
	t.Parallel()

	var (
		_ wastore.AllSessionSpecificStores = (*securestore.Store)(nil)
		_ wastore.DeviceContainer          = (*securestore.Container)(nil)
	)

	declared := declaredMethods(t)

	for iface, typ := range storeInterfaces {
		checkListed(t, iface, typ)
		checkDeclared(t, iface, declared)
	}

	// A store interface whatsmeow adds to the Device set must join the map above.
	for _, union := range []reflect.Type{reflect.TypeFor[wastore.AllSessionSpecificStores](), reflect.TypeFor[wastore.AllStores]()} {
		for m := range union.Methods() {
			if !isInterfaceMethod(m.Name) {
				t.Errorf("%s.%s belongs to no interface listed here", union.Name(), m.Name)
			}
		}
	}

	// A declared method that is in no list is an override nobody reviewed.
	all := map[string]bool{}

	for _, ms := range overridden {
		for _, m := range ms {
			all[m] = true
		}
	}

	for recv, ms := range declared {
		for m := range ms {
			if isInterfaceMethod(m) && !all[m] {
				t.Errorf("%s declares %s, which is not listed as overridden", recv, m)
			}
		}
	}
}

func isInterfaceMethod(name string) bool {
	for _, typ := range storeInterfaces {
		if _, ok := typ.MethodByName(name); ok {
			return true
		}
	}

	return false
}
