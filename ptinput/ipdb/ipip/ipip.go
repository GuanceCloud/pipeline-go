package ipip

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/GuanceCloud/cliutils/logger"
	"github.com/GuanceCloud/pipeline-go/ptinput/ipdb"
	ipipdb "github.com/ipipdotnet/ipdb-go"
)

var (
	_   ipdb.IPdb = (*IPIP)(nil)
	log           = logger.DefaultSLogger("ipip")
)

func InitLog() {
	log = logger.SLogger("ipip")
}

type cfg struct {
	dir  string
	file string
	lang string
}

type ipipSnapshot struct {
	db   *ipipdb.City
	lang string
}

type IPIP struct {
	state atomic.Pointer[ipipSnapshot]

	cfgMu sync.RWMutex
	cfg   cfg
}

const (
	CfgIPIPFile     = "ipip_file"
	CfgIPIPLanguage = "ipip_language"
)

func NewIPIP(dir string, config map[string]string) *IPIP {
	ipip := &IPIP{}
	ipip.Init(dir, config)

	return ipip
}

// Init deprecated
func (ipip *IPIP) Init(dataDir string, config map[string]string) {
	ipip.cfgMu.Lock()
	ipip.cfg.dir = dataDir

	if v, ok := config[CfgIPIPFile]; ok {
		ipip.cfg.file = v
	}

	if v, ok := config[CfgIPIPLanguage]; ok {
		ipip.cfg.lang = v
	}
	c := ipip.cfg
	ipip.cfgMu.Unlock()

	db, lang := newIPDB(c)
	ipip.state.Store(&ipipSnapshot{db: db, lang: lang})
}

func (ipip *IPIP) Reload() {
	ipip.cfgMu.RLock()
	c := ipip.cfg
	ipip.cfgMu.RUnlock()

	db, lang := newIPDB(c)
	ipip.state.Store(&ipipSnapshot{db: db, lang: lang})
}

func newIPDB(cfg cfg) (*ipipdb.City, string) {
	fp := checkPath(cfg)
	var ipdb *ipipdb.City
	if db, err := ipipdb.NewCity(fp); err != nil {
		log.Error(err)
		return nil, ""
	} else {
		ipdb = db
	}

	return ipdb, checkLang(cfg.lang, ipdb)
}

func checkPath(cfg cfg) string {
	if cfg.file != "" {
		fp := filepath.Join(cfg.dir, cfg.file)
		if _, err := os.Stat(fp); err != nil {
			log.Error(err)
			return ""
		}
		return fp
	} else {
		dLi, err := os.ReadDir(cfg.dir)
		if err != nil {
			log.Error(err)
			return ""
		}
		for _, e := range dLi {
			name := e.Name()
			if filepath.Ext(name) == ".ipdb" {
				fp := filepath.Join(cfg.dir, name)
				log.Warnf(
					"no file was specified, the file in the `%s` will be used: `%s`",
					cfg.dir, fp)
				return fp
			}
		}
	}

	log.Error("no file was specified")
	return ""
}

func checkLang(lang string, ipdb *ipipdb.City) string {
	// var lang string
	if ipdb == nil {
		return ""
	}
	langLi := ipdb.Languages()
	if lang != "" {
		for i := range langLi {
			if lang == langLi[i] {
				return lang
			}
		}
		log.Errorf("supported languages include `%v`, actual specified is `%s`",
			strings.Join(langLi, ", "), lang)
	}

	if len(langLi) > 0 {
		lang = langLi[0]
		log.Warnf("use `%s` from the provided language list `%s`",
			lang, strings.Join(langLi, ", "),
		)
		return lang
	}

	return ""
}

func (ipip *IPIP) SearchIsp(ip string) string {
	snap := ipip.state.Load()
	if snap == nil || snap.db == nil {
		return "unknown"
	}

	c, err := snap.db.FindInfo(ip, snap.lang)
	if err != nil {
		return "unknown"
	}
	return c.IspDomain
}

func (ipip *IPIP) Geo(ip string) (*ipdb.IPdbRecord, error) {
	return ipip.GeoWithChecker(ip, nil)
}

func (ipip *IPIP) GeoWithChecker(ip string, check ipdb.CheckData) (*ipdb.IPdbRecord, error) {
	snap := ipip.state.Load()
	if snap == nil || snap.db == nil {
		return nil, fmt.Errorf("IP database not found")
	}

	c, err := snap.db.FindInfo(ip, snap.lang)
	if err != nil {
		return nil, err
	}

	rec := &ipdb.IPdbRecord{
		Region:   c.RegionName,
		City:     c.CityName,
		Isp:      c.IspDomain,
		Timezone: c.Timezone,
		Areacode: c.AreaCode,
	}

	if rec.Isp == "" {
		rec.Isp = "unknown"
	}

	if c.CountryCode != "" {
		rec.Country = c.CountryCode
	} else {
		rec.Country = c.CountryName
	}

	if check != nil {
		return check(rec), nil
	} else {
		return rec.CheckData(), nil
	}
}
