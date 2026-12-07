<template>
  <div class="container">
    <div class="header-zone">
      <div class="header-left">
        <div class="title-group">
          <span class="title-kicker">MARKET OVERVIEW</span>
          <h2>走勢與全指標儀表板</h2>
        </div>
        <SymbolSearch @select="handleSymbolChange" />
      </div>
      <div class="btn-group">
        <button class="toggle-btn" :class="{ 'btn-active': showMa }" :aria-pressed="showMa" @click="handleToggleMa">〰️ MA 均線</button>
        <button class="toggle-btn" :class="{ 'btn-active': showBb }" :aria-pressed="showBb" @click="handleToggleBb">🌀 布林通道</button>
        <button class="toggle-btn" :class="{ 'btn-active': showMacd }" :aria-pressed="showMacd" @click="handleToggleMacd">📊 MACD 指標</button>
        <button class="toggle-btn" :class="{ 'btn-active': showRsi }" :aria-pressed="showRsi" @click="handleToggleRsi">📈 RSI 指標</button>
      </div>
    </div>

    <div class="chart-workspace">
      <div ref="chartContainer" class="chart-box">
        <div class="chart-legend">
          <span class="legend-title">{{ selectedSymbolLabel }} 1D</span>
          <span v-if="showMa" class="legend-item ma7">MA(7)</span>
          <span v-if="showMa" class="legend-item ma25">MA(25)</span>
          <span v-if="showBb" class="legend-item bb">BB(20, 2)</span>
        </div>
      </div>

      <div v-show="showMacd" ref="matchContainer" class="indicator-box macd-box">
        <div class="indicator-legend">
          <span class="indicator-name">MACD (12, 26, 9)</span>
          <span class="macd-dif">DIF {{ formatIndicatorValue(macdLegend.dif) }}</span>
          <span class="macd-dea">DEA {{ formatIndicatorValue(macdLegend.dea) }}</span>
          <span :class="macdLegend.hist !== null && macdLegend.hist < 0 ? 'hist-negative' : 'hist-positive'">
            HIST {{ formatIndicatorValue(macdLegend.hist) }}
          </span>
        </div>
      </div>

      <div v-show="showRsi" ref="rsiContainer" class="indicator-box rsi-box">
        <div class="indicator-legend">
          <span class="indicator-name">RSI (14)</span>
          <span class="rsi-value">{{ formatIndicatorValue(rsiLegend) }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, onMounted, onBeforeUnmount, nextTick } from 'vue';
import { createChart, CandlestickSeries, LineSeries, HistogramSeries, CrosshairMode, LineStyle } from 'lightweight-charts';
import type { Time, IChartApi, ISeriesApi, LogicalRange, MouseEventParams } from 'lightweight-charts';
import SymbolSearch from '../components/SymbolSearch.vue';

interface ApiResponse {
  time: number;
  open: number;
  high: number;
  low: number;
  close: number;
  dif: number;
  dea: number;
  hist: number;
  ma7: number;
  ma25: number;
  bbiUpper: number;
  bbiMiddle: number;
  bbiLower: number;
  rsi: number;
}

interface SymbolItem {
  exchange_symbol_id: number;
  symbol_code: string;
  name: string;
  exchange_name: string;
}

interface CrosshairValues {
  close: number;
  dif: number;
  dea: number;
  hist: number;
  rsi: number;
}

const chartContainer = ref<HTMLDivElement | null>(null);
const matchContainer = ref<HTMLDivElement | null>(null);
const rsiContainer = ref<HTMLDivElement | null>(null);

// 四個指標的顯示開關。MA 與布林通道畫在主圖上，切換只改線條可見度；
// MACD 與 RSI 是獨立圖表，切換時需要重新計算版面大小。
const showMa = ref(true);
const showBb = ref(true);
const showMacd = ref(true);
const showRsi = ref(true);
const selectedSymbolLabel = ref('Select symbol');
const macdLegend = ref({ dif: null as number | null, dea: null as number | null, hist: null as number | null });
const rsiLegend = ref<number | null>(null);
// loadKlines 需要使用 onMounted 中建立的圖表與 series，因此在 onMounted 內才指派。
let loadKlines: ((exchangeSymbolId: number) => Promise<void>) | null = null;
let cleanupChartInteractions = () => {};
let latestValues: CrosshairValues | null = null;
let isChartDataReady = false;
// 每次載入 K 線或預設商品清單都會取消前一個請求，避免較慢的舊回應覆蓋新商品的圖表；
// 離開頁面時也會取消，避免元件卸載後才回來的資料去操作已移除的圖表。
let klinesController: AbortController | null = null;
let symbolsController: AbortController | null = null;
// 使用者已自行選擇商品時，較晚回來的預設商品清單不可再覆蓋使用者的選擇。
let hasSelectedSymbol = false;
const isAbortError = (error: unknown) => error instanceof DOMException && error.name === 'AbortError';
// 以時間查詢各指標數值，讓滑鼠移到任一張圖時，三張圖的十字線與圖例能同步顯示同一根 K 線。
const crosshairValues = new Map<Time, CrosshairValues>();

const formatIndicatorValue = (value: number | null) => value === null ? '—' : value.toFixed(2);

const updateIndicatorLegends = (values: CrosshairValues | null) => {
  macdLegend.value = {
    dif: values?.dif ?? null,
    dea: values?.dea ?? null,
    hist: values?.hist ?? null,
  };
  rsiLegend.value = values?.rsi ?? null;
};


const handleSymbolChange = async (selectedSymbol: SymbolItem) => {
  hasSelectedSymbol = true;
  selectedSymbolLabel.value = `${selectedSymbol.symbol_code} / ${selectedSymbol.exchange_name}`;
  await loadKlines?.(selectedSymbol.exchange_symbol_id);
};

let mainChart: IChartApi | null = null;
let macdChart: IChartApi | null = null;
let rsiChart: IChartApi | null = null;
let candlestickSeries: ISeriesApi<"Candlestick"> | null = null;
let difSeries: ISeriesApi<"Line"> | null = null;
let rsiSeries: ISeriesApi<"Line"> | null = null;

// 主圖線條宣告在外層，讓開關函式可以調整可見度。
let ma7Series: ISeriesApi<"Line"> | null = null;
let ma25Series: ISeriesApi<"Line"> | null = null;
let bbUpperSeries: ISeriesApi<"Line"> | null = null;
let bbMiddleSeries: ISeriesApi<"Line"> | null = null;
let bbLowerSeries: ISeriesApi<"Line"> | null = null;

const resizeDashboard = () => {
  if (mainChart && chartContainer.value) mainChart.resize(chartContainer.value.clientWidth, 400);
  if (macdChart && matchContainer.value && showMacd.value) macdChart.resize(matchContainer.value.clientWidth, 120);
  if (rsiChart && rsiContainer.value && showRsi.value) rsiChart.resize(rsiContainer.value.clientWidth, 120);
};

// 三張圖上下堆疊，只在最下方那張顯示時間軸，避免重複的日期標籤。
const updateVisibleTimeScale = () => {
  mainChart?.timeScale().applyOptions({ visible: !showMacd.value && !showRsi.value });
  macdChart?.timeScale().applyOptions({ visible: showMacd.value && !showRsi.value });
  rsiChart?.timeScale().applyOptions({ visible: showRsi.value });
};

// 只切換可見度而不移除 series，重新顯示時不必再設定一次資料。
const handleToggleMa = () => {
  showMa.value = !showMa.value;
  if (ma7Series) ma7Series.applyOptions({ visible: showMa.value });
  if (ma25Series) ma25Series.applyOptions({ visible: showMa.value });
};

const handleToggleBb = () => {
  showBb.value = !showBb.value;
  if (bbUpperSeries) bbUpperSeries.applyOptions({ visible: showBb.value });
  if (bbMiddleSeries) bbMiddleSeries.applyOptions({ visible: showBb.value });
  if (bbLowerSeries) bbLowerSeries.applyOptions({ visible: showBb.value });
};

const handleToggleMacd = async () => {
  showMacd.value = !showMacd.value;
  await nextTick();
  updateVisibleTimeScale();
  resizeDashboard();
};

const handleToggleRsi = async () => {
  showRsi.value = !showRsi.value;
  await nextTick();
  updateVisibleTimeScale();
  resizeDashboard();
};

onMounted(async () => {
  if (!chartContainer.value || !matchContainer.value || !rsiContainer.value) return;

  const commonGrid = { vertLines: { color: '#f2f2f2' }, horzLines: { color: '#f2f2f2' } };
  const commonCrosshair = {
    mode: CrosshairMode.Normal,
    vertLine: { color: '#64748b', width: 1 as const, style: LineStyle.Dashed, labelBackgroundColor: '#131722' },
    horzLine: { color: '#94a3b8', width: 1 as const, style: LineStyle.Dashed, labelBackgroundColor: '#475569' },
  };
  const commonTimeScale = {
    borderColor: '#d8dee8',
    timeVisible: true,
    secondsVisible: false,
    rightOffset: 2,
    barSpacing: 8,
    minBarSpacing: 3,
  };
  const commonRightPriceScale = { borderColor: '#d8dee8', minimumWidth: 72 };

  // 1. 建立主圖（K 線、MA、布林通道）。三張圖共用網格、十字線與時間軸樣式，讓視覺對齊。
  mainChart = createChart(chartContainer.value, {
    width: chartContainer.value.clientWidth,
    height: 400,
    layout: { background: { color: '#ffffff' }, textColor: '#333333' },
    grid: commonGrid,
    crosshair: commonCrosshair,
    rightPriceScale: commonRightPriceScale,
    timeScale: { ...commonTimeScale, visible: false },
  });

  candlestickSeries = mainChart.addSeries(CandlestickSeries, {
    upColor: '#26a69a', downColor: '#ef5350', borderUpColor: '#26a69a', borderDownColor: '#ef5350', wickUpColor: '#26a69a', wickDownColor: '#ef5350',
  });

  ma7Series = mainChart.addSeries(LineSeries, { color: '#ba55d3', lineWidth: 1 });
  ma25Series = mainChart.addSeries(LineSeries, { color: '#4169e1', lineWidth: 1 });
  bbUpperSeries = mainChart.addSeries(LineSeries, { color: '#9e9e9e', lineWidth: 1, lineStyle: 2 });
  bbMiddleSeries = mainChart.addSeries(LineSeries, { color: '#ffb300', lineWidth: 1, lineStyle: 2 });
  bbLowerSeries = mainChart.addSeries(LineSeries, { color: '#9e9e9e', lineWidth: 1, lineStyle: 2 });

  // 2. 建立 MACD
  macdChart = createChart(matchContainer.value, { width: matchContainer.value.clientWidth, height: 120, layout: { background: { color: '#ffffff' }, textColor: '#333333' }, grid: commonGrid, crosshair: commonCrosshair, rightPriceScale: commonRightPriceScale, timeScale: { ...commonTimeScale, visible: false } });
  difSeries = macdChart.addSeries(LineSeries, { color: '#2196F3', lineWidth: 2 });
  const deaSeries = macdChart.addSeries(LineSeries, { color: '#FF9800', lineWidth: 2 });
  const histSeries = macdChart.addSeries(HistogramSeries, { base: 0 });

  // 3. 建立 RSI
  rsiChart = createChart(rsiContainer.value, { width: rsiContainer.value.clientWidth, height: 120, layout: { background: { color: '#ffffff' }, textColor: '#333333' }, grid: commonGrid, crosshair: commonCrosshair, rightPriceScale: commonRightPriceScale, timeScale: { ...commonTimeScale, visible: true } });
  rsiSeries = rsiChart.addSeries(LineSeries, { color: '#e91e63', lineWidth: 2 });
  const rsi30Series = rsiChart.addSeries(LineSeries, { color: '#b0bec5', lineWidth: 1, lineStyle: 3 });
  const rsi70Series = rsiChart.addSeries(LineSeries, { color: '#b0bec5', lineWidth: 1, lineStyle: 3 });

  // 4. 同步三張圖的縮放與捲動。isSyncing 防止 A 帶動 B、B 又帶動 A 的無限迴圈。
  let isSyncing = false;
  const syncRange = (range: LogicalRange | null, targetCharts: (IChartApi | null)[]) => {
    if (isSyncing || !range) return;
    isSyncing = true;
    targetCharts.forEach(chart => { if (chart) chart.timeScale().setVisibleLogicalRange(range); });
    isSyncing = false;
  };
  mainChart.timeScale().subscribeVisibleLogicalRangeChange((range) => syncRange(range, [macdChart, rsiChart]));
  macdChart.timeScale().subscribeVisibleLogicalRangeChange((range) => syncRange(range, [mainChart, rsiChart]));
  rsiChart.timeScale().subscribeVisibleLogicalRangeChange((range) => syncRange(range, [mainChart, macdChart]));

  // 程式呼叫 setCrosshairPosition 也會觸發 crosshairMove 事件，用旗標避免互相觸發。
  let isCrosshairSyncing = false;
  const syncCrosshair = (sourceChart: IChartApi, param: MouseEventParams<Time>) => {
    if (isCrosshairSyncing || !isChartDataReady) return;
    isCrosshairSyncing = true;

    try {
      const values = param.time === undefined || !param.point ? undefined : crosshairValues.get(param.time);
      if (!values || param.time === undefined) {
        if (sourceChart !== mainChart) mainChart?.clearCrosshairPosition();
        if (sourceChart !== macdChart) macdChart?.clearCrosshairPosition();
        if (sourceChart !== rsiChart) rsiChart?.clearCrosshairPosition();
        updateIndicatorLegends(latestValues);
        return;
      }

      updateIndicatorLegends(values);
      if (sourceChart !== mainChart && mainChart && candlestickSeries) {
        mainChart.setCrosshairPosition(values.close, param.time, candlestickSeries);
      }
      if (sourceChart !== macdChart && macdChart && difSeries) {
        macdChart.setCrosshairPosition(values.dif, param.time, difSeries);
      }
      if (sourceChart !== rsiChart && rsiChart && rsiSeries) {
        rsiChart.setCrosshairPosition(values.rsi, param.time, rsiSeries);
      }
    } finally {
      isCrosshairSyncing = false;
    }
  };

  const handleMainCrosshair = (param: MouseEventParams<Time>) => syncCrosshair(mainChart!, param);
  const handleMacdCrosshair = (param: MouseEventParams<Time>) => syncCrosshair(macdChart!, param);
  const handleRsiCrosshair = (param: MouseEventParams<Time>) => syncCrosshair(rsiChart!, param);
  mainChart.subscribeCrosshairMove(handleMainCrosshair);
  macdChart.subscribeCrosshairMove(handleMacdCrosshair);
  rsiChart.subscribeCrosshairMove(handleRsiCrosshair);

  cleanupChartInteractions = () => {
    mainChart?.unsubscribeCrosshairMove(handleMainCrosshair);
    macdChart?.unsubscribeCrosshairMove(handleMacdCrosshair);
    rsiChart?.unsubscribeCrosshairMove(handleRsiCrosshair);
  };

  updateVisibleTimeScale();
  window.addEventListener('resize', resizeDashboard);

  // 5. 抓取資料並繪圖。
  loadKlines = async (exchangeSymbolId: number) => {
    klinesController?.abort();
    const controller = new AbortController();
    klinesController = controller;
    isChartDataReady = false;
    try {
      const API_BASE_URL = import.meta.env.VITE_API_BASE_URL || 'http://localhost:8080';
      const response = await fetch(
        `${API_BASE_URL}/api/v1/klines?exchange_symbol_id=${encodeURIComponent(exchangeSymbolId)}`,
        { signal: controller.signal },
      );
      if (!response.ok) throw new Error('API 失敗');
      const rawData: ApiResponse[] = await response.json();
      // 解析期間若已有新請求或元件已卸載，就不要再更新圖表。
      if (controller.signal.aborted) return;
      const times = rawData.map(item => item.time as Time);

      crosshairValues.clear();
      rawData.forEach(item => {
        crosshairValues.set(item.time as Time, {
          close: item.close,
          dif: item.dif,
          dea: item.dea,
          hist: item.hist,
          rsi: item.rsi,
        });
      });
      latestValues = rawData.length > 0 ? crosshairValues.get(times[times.length - 1]) ?? null : null;
      updateIndicatorLegends(latestValues);

      candlestickSeries!.setData(rawData.map(item => ({ time: item.time as Time, open: item.open, high: item.high, low: item.low, close: item.close })));

      ma7Series!.setData(rawData.map((item, i) => ({ time: times[i], value: item.ma7 })));
      ma25Series!.setData(rawData.map((item, i) => ({ time: times[i], value: item.ma25 })));
      bbUpperSeries!.setData(rawData.map((item, i) => ({ time: times[i], value: item.bbiUpper })));
      bbMiddleSeries!.setData(rawData.map((item, i) => ({ time: times[i], value: item.bbiMiddle })));
      bbLowerSeries!.setData(rawData.map((item, i) => ({ time: times[i], value: item.bbiLower })));

      difSeries!.setData(rawData.map((item, i) => ({ time: times[i], value: item.dif })));
      deaSeries.setData(rawData.map((item, i) => ({ time: times[i], value: item.dea })));
      histSeries.setData(rawData.map((item, i) => ({ time: times[i], value: item.hist, color: item.hist >= 0 ? '#26a69a' : '#ef5350' })));

      rsiSeries!.setData(rawData.map((item, i) => ({ time: times[i], value: item.rsi })));
      rsi30Series.setData(rawData.map((_, i) => ({ time: times[i], value: 30 })));
      rsi70Series.setData(rawData.map((_, i) => ({ time: times[i], value: 70 })));

      mainChart!.timeScale().fitContent();
      const logicalRange = mainChart!.timeScale().getVisibleLogicalRange();
      if (logicalRange) {
        if (macdChart) macdChart.timeScale().setVisibleLogicalRange(logicalRange);
        if (rsiChart) rsiChart.timeScale().setVisibleLogicalRange(logicalRange);
      }
      // 資料就緒前不同步十字線，避免查到上一個商品留下的數值。
      isChartDataReady = true;
    } catch (error) {
      if (isAbortError(error)) return;
      console.error('抓取失敗:', error);
    }
  };

  // 進入頁面時預設顯示清單中的第一個商品。
  symbolsController = new AbortController();
  try {
    const API_BASE_URL = import.meta.env.VITE_API_BASE_URL || 'http://localhost:8080';
    const response = await fetch(`${API_BASE_URL}/api/v1/symbols`, { signal: symbolsController.signal });
    if (!response.ok) throw new Error('API 失敗');
    const symbols: SymbolItem[] = await response.json();
    if (!hasSelectedSymbol && symbols.length > 0) {
      await handleSymbolChange(symbols[0]);
    }
  } catch (error) {
    if (isAbortError(error)) return;
    console.error('載入預設商品失敗:', error);
  }
});

// 圖表物件與事件監聽不會隨元件自動釋放，離開頁面時需手動移除，避免記憶體洩漏。
onBeforeUnmount(() => {
  klinesController?.abort();
  symbolsController?.abort();
  klinesController = null;
  symbolsController = null;
  cleanupChartInteractions();
  window.removeEventListener('resize', resizeDashboard);
  mainChart?.remove();
  macdChart?.remove();
  rsiChart?.remove();
  mainChart = null;
  macdChart = null;
  rsiChart = null;
  candlestickSeries = null;
  difSeries = null;
  rsiSeries = null;
  loadKlines = null;
  isChartDataReady = false;
  crosshairValues.clear();
});
</script>

<style scoped>
.container {
  min-height: calc(100vh - 92px);
  padding: clamp(18px, 2vw, 28px);
  background: linear-gradient(145deg, #f8fafc 0%, #eef3f9 100%);
  border: 1px solid #e2e8f0;
  border-radius: 14px;
  color: #131722;
}

.header-zone {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 24px;
  margin-bottom: 20px;
}

.header-left {
  display: flex;
  align-items: center;
  gap: 24px;
  min-width: 0;
}

.title-group {
  flex: 0 0 auto;
}

.title-kicker {
  display: block;
  margin-bottom: 3px;
  color: #2962ff;
  font-size: 0.68rem;
  font-weight: 800;
  letter-spacing: 0.12em;
}

.title-group h2 {
  color: #131722;
  font-size: clamp(1.25rem, 1.6vw, 1.65rem);
  line-height: 1.25;
}

.btn-group {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  flex-wrap: wrap;
}

.toggle-btn {
  padding: 9px 14px;
  font-size: 14px;
  font-weight: 700;
  background-color: #ffffff;
  color: #475569;
  border: 1px solid #cbd5e1;
  border-radius: 8px;
  cursor: pointer;
  box-shadow: 0 1px 2px rgba(15, 23, 42, 0.04);
  transition: color 0.2s ease, background-color 0.2s ease, border-color 0.2s ease, transform 0.2s ease;
}

.toggle-btn:hover {
  color: #1d4ed8;
  background-color: #f8fbff;
  border-color: #93b4ff;
  transform: translateY(-1px);
}

.btn-active {
  background-color: #eaf1ff;
  color: #1d4ed8;
  border-color: #2962ff;
}

.chart-workspace {
  width: 100%;
  overflow: hidden;
  background-color: #ffffff;
  border: 1px solid #e2e8f0;
  border-radius: 10px;
  box-shadow: 0 10px 30px rgba(15, 23, 42, 0.08);
}

.chart-box {
  position: relative;
  width: 100%;
  height: 400px;
  background-color: white;
  overflow: hidden;
}

/* 新增圖例的樣式 */
.chart-legend {
  position: absolute;
  top: 12px;
  left: 15px;
  z-index: 10;
  display: flex;
  gap: 12px;
  font-size: 13px;
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Arial, sans-serif;

  pointer-events: none;
}

.legend-title {
  font-weight: 700;
  color: #131722;
}

.legend-item {
  font-weight: 600;
}

/* 顏色與你 Go 後端 / TS 設定的顏色完全對齊 */
.legend-item.ma7 {
  color: #ba55d3;
}

/* 紫色 */
.legend-item.ma25 {
  color: #4169e1;
}

/* 藍色 */
.legend-item.bb {
  color: #ffb300;
}

/* 以布林中軌的黃色做代表 */

.indicator-box {
  position: relative;
  width: 100%;
  height: 120px;
  background-color: white;
  overflow: hidden;
  border-top: 1px solid #e2e8f0;
}

.indicator-legend {
  position: absolute;
  top: 8px;
  left: 15px;
  z-index: 10;
  display: flex;
  align-items: center;
  gap: 10px;
  max-width: calc(100% - 90px);
  color: #475569;
  font-size: 12px;
  font-weight: 600;
  pointer-events: none;
}

.indicator-name {
  color: #131722;
  font-weight: 700;
}

.macd-dif {
  color: #2196f3;
}

.macd-dea {
  color: #ff9800;
}

.hist-positive {
  color: #0f9f91;
}

.hist-negative {
  color: #ef5350;
}

.rsi-value {
  color: #e91e63;
}

@media (max-width: 1100px) {
  .header-zone,
  .header-left {
    align-items: stretch;
    flex-direction: column;
  }

  .header-zone,
  .header-left {
    gap: 14px;
  }

  .btn-group {
    justify-content: flex-start;
  }
}

@media (max-width: 640px) {
  .container {
    padding: 14px;
    border-radius: 10px;
  }

  .toggle-btn {
    flex: 1 1 calc(50% - 4px);
  }

  .indicator-legend {
    gap: 6px;
    font-size: 11px;
  }

  .indicator-name {
    display: none;
  }
}
</style>
