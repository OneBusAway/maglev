package restapi

import (
	"net/http"

	"golang.org/x/text/language"
	"maglev.onebusaway.org/internal/gtfs"
	"maglev.onebusaway.org/internal/models"
	"maglev.onebusaway.org/internal/utils"
)

type translator func(lang string, cache *gtfs.TranslationCache)

func (api *RestAPI) translate(w http.ResponseWriter, r *http.Request, translators ...translator) {
	w.Header().Add("Vary", "Accept-Language")

	if len(translators) == 0 {
		return
	}

	matched := api.resolveTranslationLang(r)
	if matched == "" {
		return
	}

	cache := api.GtfsManager.GetTranslations()

	if cache == nil {
		return
	}

	for _, translator := range translators {
		translator(matched, cache)
	}
}

func (api *RestAPI) resolveTranslationLang(r *http.Request) string {
	if r == nil || api.GtfsManager == nil {
		return ""
	}

	rawLang := r.URL.Query().Get("lang")
	if rawLang == "" {
		rawLang = r.Header.Get("Accept-Language")
	}
	if rawLang == "" {
		return ""
	}

	tags, _, err := language.ParseAcceptLanguage(rawLang)
	if err != nil || len(tags) == 0 {
		return ""
	}

	cache := api.GtfsManager.GetTranslations()
	if cache == nil {
		return ""
	}

	for _, tag := range tags {
		normalized := utils.NormalizeLang(tag.String())
		if _, ok := cache.Languages[normalized]; ok {
			return normalized
		}
		base, _ := tag.Base()
		normalized = utils.NormalizeLang(base.String())
		if _, ok := cache.Languages[normalized]; ok {
			return normalized
		}
	}

	return ""
}

func translateStops(stops ...[]*models.Stop) translator {
	return func(lang string, cache *gtfs.TranslationCache) {
		for _, stopSlice := range stops {
			for _, stop := range stopSlice {
				if stop == nil {
					continue
				}
				recordID, err := utils.ExtractCodeID(stop.ID)
				if err != nil {
					recordID = stop.ID
				}
				fields := map[string]*string{
					"stop_name":     &stop.Name,
					"tts_stop_name": &stop.TTSStopName,
				}

				idKey := gtfs.TranslationIDKey{
					TableName: "stops",
					RecordID:  recordID,
					SubID:     "",
					Language:  lang,
				}
				translated := cache.IDCache[idKey]

				for fieldName, target := range fields {
					if trans, ok := translated[fieldName]; ok {
						*target = trans
						continue
					}
					if *target == "" {
						continue
					}
					valKey := gtfs.TranslationValKey{
						TableName:  "stops",
						FieldValue: *target,
						Language:   lang,
					}
					if trans, ok := cache.ValueCache[valKey][fieldName]; ok {
						*target = trans
					}
				}
			}
		}
	}
}
