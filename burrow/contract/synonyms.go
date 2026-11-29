package contract

var verbSynonyms = map[string]string{
	"fetch": "get", "retrieve": "get", "load": "get", "read": "get", "obtain": "get",
	"make": "create", "new": "create", "build": "create", "generate": "create", "add": "create",
	"remove": "delete", "destroy": "delete", "drop": "delete", "erase": "delete",
	"modify": "update", "edit": "update", "change": "update", "patch": "update",
	"check": "validate", "verify": "validate", "assert": "validate",
	"transform": "convert", "translate": "convert", "map": "convert",
	"post": "send", "emit": "send", "publish": "send", "dispatch": "send",
	"decode": "parse", "deserialize": "parse", "unmarshal": "parse",
	"encode": "format", "serialize": "format", "marshal": "format", "render": "format",
	"reattempt": "retry",
}
