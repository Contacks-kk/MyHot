package market

import "time"

const (
	firstEquityCalendarYear = 2026
	lastEquityCalendarYear  = 2027
	regularCloseHour        = 16
	earlyCloseHour          = 13
	holidayCloseHour        = 0
)

// equityCloseExceptions lists the U.S. regular-session exceptions in New York time.
// Sources: https://www.nyse.com/trade/hours-calendars,
// https://www.nasdaq.com/market-activity/stock-market-holiday-schedule,
// and https://www.nasdaq.com/docs/2027-trading-calendar.
var equityCloseExceptions = map[string]int{
	"2026-01-01": holidayCloseHour,
	"2026-01-19": holidayCloseHour,
	"2026-02-16": holidayCloseHour,
	"2026-04-03": holidayCloseHour,
	"2026-05-25": holidayCloseHour,
	"2026-06-19": holidayCloseHour,
	"2026-07-03": holidayCloseHour,
	"2026-09-07": holidayCloseHour,
	"2026-11-26": holidayCloseHour,
	"2026-11-27": earlyCloseHour,
	"2026-12-24": earlyCloseHour,
	"2026-12-25": holidayCloseHour,
	"2027-01-01": holidayCloseHour,
	"2027-01-18": holidayCloseHour,
	"2027-02-15": holidayCloseHour,
	"2027-03-26": holidayCloseHour,
	"2027-05-31": holidayCloseHour,
	"2027-06-18": holidayCloseHour,
	"2027-07-05": holidayCloseHour,
	"2027-09-06": holidayCloseHour,
	"2027-11-25": holidayCloseHour,
	"2027-11-26": earlyCloseHour,
	"2027-12-24": holidayCloseHour,
}

/** equitySessions returns regular-session status for the supported U.S. equity symbols. */
func equitySessions(now time.Time) map[string]MarketSession {
	local := now.In(newYork)
	if local.Year() < firstEquityCalendarYear || local.Year() > lastEquityCalendarYear {
		return nil
	}

	session := regularEquitySession(local)
	sessions := make(map[string]MarketSession)
	for _, symbol := range supportedSymbols {
		switch symbol.Exchange {
		case "NASDAQ", "NYSE Arca":
			sessions[symbol.Symbol] = session
		}
	}
	return sessions
}

/** regularEquitySession finds the current or next regular session in the covered calendar. */
func regularEquitySession(now time.Time) MarketSession {
	session := MarketSession{
		Closed:   true,
		TimeZone: newYork.String(),
	}
	for day := now; day.Year() <= lastEquityCalendarYear; day = day.AddDate(0, 0, 1) {
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			continue
		}
		closeHour, hasException := equityCloseExceptions[day.Format(time.DateOnly)]
		if !hasException {
			closeHour = regularCloseHour
		}
		if closeHour == holidayCloseHour {
			continue
		}

		year, month, date := day.Date()
		open := time.Date(year, month, date, 9, 30, 0, 0, newYork)
		if now.Before(open) {
			session.NextOpenAt = open.Unix()
			return session
		}
		close := time.Date(year, month, date, closeHour, 0, 0, 0, newYork)
		if now.Before(close) {
			session.Closed = false
			return session
		}
	}
	return session
}
